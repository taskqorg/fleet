// Gateway snapshot publishing, secret directory sync, periodic reconciliation, and in-process gateway calls.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/githubapp"
	"fleet/obs"
)

func init() {
	onStart(func(ctx context.Context, a *App) {
		if err := a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
			if err := revokeSteps(q); err != nil {
				return err
			}
			return connSync(q)
		}); err != nil {
			log.Printf("connections sync: %v", err)
		}
		repair := func(ctx context.Context) error {
			return a.store.Write(ctx, nil, []string{GLOBAL}, accessConnectionsRepair)
		}
		if err := repair(ctx); err != nil {
			log.Printf("repair access connections: %v", err)
			untilDone(ctx, "repair access connections", 3*time.Second, repair)
		}
		if err := writeSnapshot(ctx, a, "startup", "sync"); err != nil {
			log.Printf("snapshot: %v", err)
		}
		// Spool ingest and token revocation (FLEET_CONNECTION_TICK_MS: test seam, 0 turns it off); usage reconcile every 10 min.
		every(ctx, "connections", envMs("FLEET_CONNECTION_TICK_MS", 3000), func(ctx context.Context) error {
			err := connTickPass(ctx, a)
			if err != nil {
				log.Printf("connections tick: %v", err)
			}
			return err
		})
		every(ctx, "reconcile", envMs("FLEET_RECONCILE_MS", 600000), func(ctx context.Context) error {
			return errors.Join(connReconcile(ctx, a), cloudflareTokenEnds(ctx, a))
		})
	})
}

// Snapshot (§3). Built in its own read transaction, so it shows only committed rows. It writes nothing, and every hub
// token asks for the grants of the same connections, so one snapshot reads each connection's grant once. The answer ends
// with the snapshot, a failed read is not kept, and accessGrantServing compares expires_at at each use.
func connSnapshot(q *Request) (contract.GatewaySnapshot, error) {
	return memoStill(q, []string{"-- name: AccessGrantByConnection "}, readSnapshot)
}

func readSnapshot(q *Request) (contract.GatewaySnapshot, error) {
	snap := contract.GatewaySnapshot{Schema: 2, GeneratedMs: nowMs(), Providers: snapshotProviders(), Connections: map[string]contract.GatewayConnection{},
		Tokens: []contract.GatewayRunToken{}, UsageTokenSha256: sha256hex([]byte(usageToken))}
	blocked, err := blockedConnections(q)
	if err != nil {
		return snap, err
	}
	connections, err := apiConnectionAll(q)
	if err != nil {
		return snap, err
	}
	httpConnections := map[string]apiConnection{}
	groupConnections := map[string]apiConnection{}
	restrictedGrants := map[string]accessGrant{}
	writeSQL := map[string]bool{} // database write grants: only the hub tokens of their people reach them
	for _, c := range connections {
		if c.Access.Groups != nil {
			groupConnections[c.Name] = c
		}
		ks, err := connKeys(q, c.Name)
		if err != nil {
			return snap, err
		}
		keys := []contract.GatewayKey{}
		for _, k := range ks {
			// A retired HTTP key can still be in the gateway's cache. Its
			// fingerprint scopes response redaction without making it usable.
			if k.State == "retired" && c.Provider != contract.ProjectHTTPProvider {
				continue
			}
			e := contract.GatewayKey{Id: strings.TrimPrefix(k.ID, "key:"), State: k.State, Kind: k.Kind}
			if k.EnabledAt != nil {
				ms := int64(*k.EnabledAt)
				e.EnabledAt = &ms
			}
			var used *float64
			if source := gatewayProviders[c.Provider].Usage; source != nil && !valueOr(source.Balance) && k.UsageLast != nil {
				used = &k.UsageLast.Usage // the provider's own number for its current period
			} else if k.UsageBaseline != nil {
				used = k.UsageBaseline.Recorded
			}
			if used != nil && *used >= 0 {
				u := int64(*used)
				e.Usage = &u
			}
			keys = append(keys, e)
		}
		bl := []string{}
		if blocked[c.Name] {
			bl = append(bl, "connection")
		}
		tools := c.Tools
		if tools == nil {
			tools = []string{}
		}
		if c.Provider == telegramConn {
			// The Telegram channel's own connection offers every tool of this build: a release that adds one (rich
			// messages, the command menu) must not wait for an owner's grant, or the chat's outbox stops behind it.
			tools = toolNames(telegramConn)
		}
		gc := contract.GatewayConnection{Provider: c.Provider, Tools: tools, Intake: c.Intake, Keys: keys, Blocked: bl}
		if c.Provider == contract.ProjectHTTPProvider {
			gc.Http = c.HTTP
			httpConnections[c.Name] = c
		}
		if isAccessProvider(c.Provider) {
			g, accessErr := accessGrantServing(q, c.Name)
			if accessErr == nil {
				gc.Access, accessErr = accessGatewayAccess(q, g)
			}
			if accessErr != nil {
				log.Printf("connection %s: access not published: %v", c.Name, accessErr)
			}
			if g != nil && grantRestricted(*g) {
				restrictedGrants[c.Name] = *g
			}

			if gc.Access != nil && gc.Access.Level == contract.GatewayAccessLevelWrite && c.Provider != "project-files" && c.Provider != serverCommandsProvider {
				writeSQL[c.Name] = true
			}
		}
		// A value that does not decode leaves this connection at its defaults; it never blocks every other one.
		if limits, err := c.limits(); err != nil {
			log.Printf("connection %s: limits not published: %v", c.Name, err)
		} else if limits != (contract.GatewayLimits{}) {
			gc.Limits = &limits
		}
		if policy, err := c.keyPolicy(); err != nil {
			log.Printf("connection %s: keyPolicy not published: %v", c.Name, err)
		} else if !keyPolicyEmpty(policy) {
			gc.KeyPolicy = &policy
		}
		if gc.Provider == "youtrack" {
			// Keep issue_get URLs for connections and existing tokens without the replacement download tool.
			const legacyProvider = "youtrack-legacy-attachments"
			if _, ok := snap.Providers[legacyProvider]; !ok {
				p := snap.Providers[gc.Provider]
				p.Tools = maps.Clone(p.Tools)
				issue := p.Tools["issue_get"]
				issue.Path = strings.Replace(issue.Path, "attachments(id,name,size,mimeType,comment(id))", "attachments(name,url,size)", 1)
				p.Tools["issue_get"] = issue
				snap.Providers = maps.Clone(snap.Providers)
				snap.Providers[legacyProvider] = p
			}
			if !slices.Contains(gc.Tools, "attachment_get") {
				gc.Provider = legacyProvider
			}
		}
		snap.Connections[c.Name] = gc
	}
	toks, err := runTokensOpen(q)
	if err != nil {
		return snap, err
	}
	people := map[string]*Person{}
	person := func(email string) *Person {
		if p, ok := people[email]; ok {
			return p
		}
		p, _ := resolveAccessTx(q.ctx(), q.tx, email)
		people[email] = p
		return p
	}
	for _, t := range toks {
		if t.revoked() {
			continue
		}
		if project, email := deref(t.ProjectID), deref(t.DirectedBy); project != "" && personEmail.MatchString(email) &&
			!mayAccessProjectID(person(email), project) {
			continue
		}
		var conns []string
		if strings.HasPrefix(deref(t.Personal), agentHubTokenPrefix) {
			conns = agentHubGatewayConnections(q, deref(t.DirectedBy), connections)
		} else {
			conns = make([]string, 0, len(t.Connections))
			for _, name := range t.Connections {
				if writeSQL[name] || t.Personal != nil && slices.Contains(hubOnlyProviders, snap.Connections[name].Provider) {
					continue
				}
				if g, ok := restrictedGrants[name]; ok {
					p := person(deref(t.DirectedBy))
					if !mayAccessProjectID(p, g.ProjectID) || !grantAudienceAllows(g, p) {
						continue
					}
				}
				if c, ok := groupConnections[name]; ok {
					run := mintRun{DirectedBy: t.DirectedBy, ProjectID: t.ProjectID, ExperimentID: t.ExperimentID, SubscriptionHolder: t.SubscriptionHolder}
					if !connAllowedFor(c, run) && !hasNamedSource(audienceSource(person(deref(t.DirectedBy)), nil, c.Access.groupIDs())) {
						continue
					}
				}
				conns = append(conns, name)
			}
		}
		// Re-evaluate every previously minted project HTTP grant against the live policy.
		// A site grant is only invoked with its coordinator-issued service credential.
		conns = slices.DeleteFunc(conns, func(name string) bool {
			c, ok := httpConnections[name]
			return ok && !connAllowedFor(c, mintRun{ExecutionID: t.ExecutionID, DirectedBy: t.DirectedBy,
				ProjectID: t.ProjectID, ExperimentID: t.ExperimentID, PipelineRunID: t.PipelineRunID,
				Personal: t.Personal, SystemActor: t.SystemActor})
		})
		var agentHub *bool
		if strings.HasPrefix(deref(t.Personal), agentHubTokenPrefix) {
			agentHub = new(true)
		}
		downloads := t.FileDownloads
		if downloads == nil {
			downloads = []string{}
		}
		snap.Tokens = append(snap.Tokens, contract.GatewayRunToken{Sha256: t.Sha256, ExecutionId: deref(t.ExecutionID), DirectedBy: deref(t.DirectedBy),
			ProjectId: deref(t.ProjectID), ExperimentId: deref(t.ExperimentID), Connections: conns, FileDownloads: downloads, SystemActor: t.SystemActor, AgentHub: agentHub, BugsinkProjects: t.BugsinkProjects, RefusedTools: t.RefusedTools})
	}
	return snap, nil
}

var (
	snapshotMu sync.Mutex
	// One identity for this mutex's lifetime, so waits and holds can be joined
	// by overlapping intervals even across traces, without joining restarts.
	snapshotLockID = newID()
)

func gatewayTiming(ctx context.Context, stage, caller string) (context.Context, *obs.Span) {
	// Timing readings stay out of the operation error-spike rule. Existing
	// Telegram and Delivery operation spans keep their existing status coverage.
	if deliverySpanParent(obs.From(ctx)) {
		ctx = context.WithValue(ctx, deliveryGatewayTimingKey{}, true)
	}
	ctx, span := obs.Start(ctx, "gateway."+stage, obs.KindCheck)
	span.Set("fleet.caller", caller)
	return ctx, span
}

func writeSnapshot(ctx context.Context, a *App, caller, mode string) (err error) {
	if gatewayDir() == "" {
		return nil
	}
	pollCtx := ctx // the pre-existing Telegram spans are direct children of the poll
	ctx, snapshot := gatewayTiming(ctx, "snapshot", caller)
	snapshot.Set("fleet.publication_mode", mode)
	snapshot.Set("fleet.snapshot_lock", snapshotLockID)
	defer func() { snapshot.End(err) }()
	_, wait := obs.Start(ctx, "gateway.snapshot-lock-wait", obs.KindCheck)
	_, pollWait := telegramPollStage(pollCtx, "snapshot-wait")
	snapshotMu.Lock()
	defer snapshotMu.Unlock()
	acquired := time.Now()
	wait.End(nil)
	pollWait.End(nil)
	ctx, hold := obs.StartAt(ctx, "gateway.snapshot-lock-hold", obs.KindCheck, acquired)
	defer func() { hold.End(err) }()
	var s contract.GatewaySnapshot
	readCtx, read := gatewayTiming(ctx, "snapshot-read", caller)
	_, pollRead := telegramPollStage(pollCtx, "snapshot-read")
	err = a.store.Read(readCtx, nil, func(q *Request) (err error) { s, err = connSnapshot(q); return })
	pollRead.End(err)
	read.End(err)
	if err != nil {
		return err
	}
	_, publication := obs.Start(ctx, "gateway.snapshot-publication", obs.KindCheck)
	_, pollPublication := telegramPollStage(pollCtx, "snapshot-publication")
	defer func() { pollPublication.End(err); publication.End(err) }()
	if err := os.MkdirAll(gatewayDir(), 0o750); err != nil {
		return err
	}
	file := filepath.Join(gatewayDir(), "snapshot.json")
	tmp := fmt.Sprintf("%s.%d.tmp", file, os.Getpid())
	if err := os.WriteFile(tmp, jsonBytes(s), 0o640); err != nil {
		return err
	}
	return os.Rename(tmp, file)
}

// publish: the snapshot is rewritten after the caller's transaction commits (coalesced). A rewrite scheduled before the
// commit would read the old rows, and the tick does not republish on every change.
func publish(q *Request) {
	ctx := q.baseCtx()
	caller, _ := ctx.Value(gatewayMintCallerKey{}).(string)
	schedule := func() { schedulePublish(ctx, firstString(caller, "transaction")) }
	if q.tx == nil {
		schedule()
		return
	}
	afterCommit(q, schedule)
}

// The coalescer keeps the last trigger's attribution and trace identity, using
// its own background context for execution and cancellation.
type snapshotTrigger struct {
	app         *App
	caller      string
	traceparent string
	run         obs.Run
}

func schedulePublish(ctx context.Context, caller string) {
	if a := runningApp; a != nil {
		publishSnapshot(snapshotTrigger{a, caller, obs.Traceparent(ctx), obs.RunOf(ctx)})
	}
}

const snapshotCoalescing = coalescedSerial

var publishSnapshot = coalesced("snapshot", func(ctx context.Context, trigger snapshotTrigger) error {
	ctx = obs.WithRemote(obs.WithRun(ctx, trigger.run), trigger.traceparent)
	return writeSnapshot(ctx, trigger.app, trigger.caller, "coalesced")
}, snapshotCoalescing)

// secretFilesHolder: whether files in the secret directory may register keys for a connection held by holder: the owner,
// or a known person with full access (site-agents creates connections for the owner). Another holder's connection never
// gets keys an operator placed on the host.
func secretFilesHolder(q *Request, holder, owner string) bool {
	if holder == owner {
		return true
	}
	p := q.peopleSnapshot().person(holder)
	return p != nil && fullAccess(p)
}

// connSync: key files without a row are registered; a directory without a connection becomes one (owner-held, every project).
func connSync(q *Request) error {
	if secretDir() == "" {
		return nil
	}
	root := filepath.Join(secretDir(), "connections")
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	owner := ownerEmailOf(q.app)
	for _, ent := range entries {
		name := ent.Name()
		if !connName.MatchString(name) || !ent.IsDir() {
			continue
		}
		c, err := apiConnectionMaybe(q, "connection:"+name)
		if err != nil {
			return err
		}
		if c != nil && !secretFilesHolder(q, c.Holder, owner) {
			log.Printf("secret directory %s: connection is held by %v, files not registered", name, c.Holder)
			continue
		}
		if c == nil {
			if _, known := gatewayProviders[name]; !known || name == contract.ProjectHTTPProvider {
				continue
			}
			nc := apiConnection{ID: "connection:" + name, Name: name, Provider: name, Holder: owner, Access: connAccess{Projects: []string{"*"}}.stored(),
				Intake: "all", Tools: defaultConnectionTools(name), Comment: "", billingMark: billingFrom(contract.BillingPerUse), CreatedAt: jsonBytes(nowMs())}
			if err := apiConnectionPut(q, nc); err != nil {
				return err
			}
		}
		files, _ := os.ReadDir(filepath.Join(root, name))
		for _, f := range files {
			if m := stagedKey.FindStringSubmatch(f.Name()); m != nil {
				// An add a crash interrupted: its bytes count only when the row committed.
				k, err := connKeyMaybe(q, "key:"+m[1])
				if err != nil {
					return err
				}
				staged := filepath.Join(root, name, f.Name())
				if k != nil && k.State != "retired" && k.ConnectionID == name {
					os.Rename(staged, filepath.Join(root, name, m[1]))
				} else {
					os.Remove(staged)
				}
				continue
			}
			if !keyFile.MatchString(f.Name()) {
				continue
			}
			b, err := os.ReadFile(filepath.Join(root, name, f.Name()))
			if err != nil {
				log.Printf("secret file %s %s: %v", name, f.Name(), err)
				continue
			}
			value := strings.TrimSpace(string(b))
			var kind *string
			if strings.HasPrefix(value, githubapp.SealedPrefix) {
				if (c == nil && name != "github") || (c != nil && c.Provider != "github") {
					continue
				}
				value, err = githubapp.Open(secretDir(), f.Name(), value)
				if err != nil {
					log.Printf("GitHub App credential %s/%s could not be decrypted", name, f.Name())
					continue
				}
				if _, err := githubapp.Parse(value); err != nil {
					log.Printf("GitHub App credential %s/%s is invalid", name, f.Name())
					continue
				}
				kind = strPtr(githubapp.Kind)
			}
			if fingerprint(value) != f.Name() {
				continue // a renamed or edited file never registers under a wrong fingerprint
			}
			if k, err := connKeyMaybe(q, "key:"+f.Name()); err != nil {
				return err
			} else if k != nil && k.State == "retired" {
				os.Remove(filepath.Join(root, name, f.Name())) // a retirement committed before a crash removed the value
			} else if k == nil {
				by := "import"
				if err := connKeyPut(q, connKey{ID: "key:" + f.Name(), ConnectionID: name, Fingerprint: f.Name(), Kind: kind, State: "active", AddedAt: float64(nowMs()), AddedBy: &by}); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

var (
	lastBlockedMu sync.Mutex
	lastBlocked   string
)

// One pass: ingest and revoke tokens of ended or unknown runs without GLOBAL, republish when the blocked set changed.
func connTickPass(ctx context.Context, a *App) error {
	ingestCtx, ingest := obs.Start(ctx, "connections.ingest", obs.KindInternal)
	_, ingestErr := connIngestPass(ingestCtx, a)
	ingest.End(ingestErr)
	var blockedJSON string
	revokeErr := runPassItems(ctx, a, "connections", &a.tokenCleanupCursor, 0, nil,
		func(q *Request, _ *passCursor) ([]string, error) { return q.db().DanglingRunTokens(q.ctx()) },
		func(id string) (int64, string) { return 0, id },
		func(q *Request, id string) error {
			if err := q.db().LockDanglingRunTokenExecution(q.ctx(), id); err != nil {
				return err
			}
			n, err := q.db().RevokeDanglingRunToken(q.ctx(), id)
			if n > 0 {
				publish(q)
			}
			return err
		},
	)
	if ingestErr != nil {
		return errors.Join(ingestErr, revokeErr) // budget publication needs a settled ingest observation
	}
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		b, err := blockedConnections(q)
		if err != nil {
			return err
		}
		names := []string{}
		for k, v := range b {
			if v {
				names = append(names, k)
			}
		}
		sort.Strings(names)
		blockedJSON = string(jsonBytes(names))
		return nil
	}); err != nil {
		return errors.Join(revokeErr, err)
	}
	lastBlockedMu.Lock()
	changed := blockedJSON != lastBlocked
	if changed {
		lastBlocked = blockedJSON
	}
	lastBlockedMu.Unlock()
	if changed {
		schedulePublish(ctx, "connections-tick")
	}
	return revokeErr
}

// usageReport: the gateway's per-key provider usage (GET /v1/usage).
type usageReport struct {
	At   json.RawMessage  `json:"at"`
	Keys []usageReportKey `json:"keys"`
	Ends []usageReportKey `json:"ends"`
}

type usageReportKey struct {
	Connection string          `json:"connection"`
	Key        string          `json:"key"`
	Usage      json.RawMessage `json:"usage"`
	Cycle      *float64        `json:"cycle"`
	Unknown    json.RawMessage `json:"unknown"`
	ExpiresAt  *string         `json:"expiresAt"`
}

// Reconcile (§2): the provider's usage or balance against the amounts recorded through the gateway, per closed UTC day.
func connReconcile(ctx context.Context, a *App) error {
	if gatewayURL() == "" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, "GET", gatewayURL()+"/v1/usage", nil)
	if err != nil {
		return connReconcileMarkUnknown(ctx, a, "usage request: invalid gateway URL")
	}
	req.Header.Set("Authorization", "Bearer "+usageToken)
	res, err := usageClient.Do(req)
	if err != nil {
		reason := fmt.Sprintf("usage request: %v", err)
		if usageToken != "" {
			reason = strings.ReplaceAll(reason, usageToken, "[redacted]")
		}
		return connReconcileMarkUnknown(ctx, a, reason)
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		return connReconcileMarkUnknown(ctx, a, fmt.Sprintf("usage HTTP %d", res.StatusCode))
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20+1))
	if err != nil {
		return connReconcileMarkUnknown(ctx, a, "usage reply read error")
	}
	if len(body) > 1<<20 {
		return connReconcileMarkUnknown(ctx, a, "usage reply too large")
	}
	var report usageReport
	if err := json.Unmarshal(body, &report); err != nil || report.Keys == nil {
		return connReconcileMarkUnknown(ctx, a, "usage reply invalid JSON")
	}
	if !isNull(report.At) {
		if _, ok := jsonAs[float64](report.At); !ok {
			return connReconcileMarkUnknown(ctx, a, "usage reply invalid JSON")
		}
	}
	at := orNull(report.At)
	if isNull(at) {
		at = jsonBytes(nowMs())
	}
	cursor := &a.usageReconcileCursor
	coverageErr := a.store.Read(ctx, nil, func(q *Request) error {
		return checkUsageReportCoverage(q, report.Keys)
	})
	cursor.unavailable = coverageErr != nil
	defer func() { cursor.unavailable = false }()
	connections, waiting := map[string]apiConnection{}, map[string]bool{}
	reported, changed := map[string]int{}, false
	observedKeys := make(map[string]bool, len(report.Keys))
	silent, unread := map[string]bool{}, map[string]bool{}
	// No GLOBAL: an item writes one key row under its row lock, as ingest does, and ConnRecorded reads the calls of a
	// connection, which takes long.
	reconcileErr := runPassItems(ctx, a, "reconcile", cursor, 0, nil,
		func(q *Request, _ *passCursor) ([]usageReportKey, error) {
			all, err := apiConnectionAll(q)
			if err != nil {
				return nil, err
			}
			for _, c := range all {
				connections[c.Name] = c
			}
			for _, row := range report.Keys {
				k, err := connKeyMaybe(q, "key:"+row.Key)
				if err != nil {
					return nil, err
				}
				if k != nil {
					reported[k.ConnectionID]++
					observedKeys[k.ID] = true
				}
			}
			jobs, err := jobsUnread(q, time.Now())
			for _, j := range jobs {
				waiting[j.Connection] = true
			}
			return report.Keys, err
		},
		func(row usageReportKey) (int64, string) { return 0, row.Key },
		func(q *Request, row usageReportKey) error {
			k, err := connKeyForUpdate(q, "key:"+row.Key)
			if err != nil || k == nil {
				return err
			}
			if usage, ok := jsonAs[float64](row.Usage); !ok {
				cursor.unavailable = true
				rc := keyReconcile{}
				if k.Reconcile != nil {
					rc = *k.Reconcile
				}
				unknown := "no usage reported"
				if s, ok := jsonAs[string](row.Unknown); ok {
					unknown = s
				} else if !isNull(row.Unknown) {
					unknown = string(row.Unknown)
				}
				rc.At, rc.Unknown = at, &unknown
				k.Reconcile = &rc
				reason, _, _ := strings.Cut(unknown, ":") // the rest of a network error stays on the key
				if usageProviderSilent(reason) {
					silent[k.ConnectionID+": "+reason] = true
				} else {
					unread[k.ConnectionID+": "+reason] = true
				}
			} else {
				if k.UsageBaseline == nil {
					k.UsageBaseline = &usageBaseline{Usage: usage, At: at}
				}
				since, _ := jsonAs[float64](k.UsageBaseline.At)
				now, _ := jsonAs[float64](at)
				recorded, err := q.db().ConnRecorded(q.ctx(), db.ConnRecordedParams{Connection: k.ConnectionID, Fingerprint: &k.Fingerprint, Since: int64(since), Until: int64(now) + 1})
				if err != nil {
					return err
				}
				k.UsageBaseline.Recorded = &recorded.Amount
				source := gatewayProviders[connections[k.ConnectionID].Provider].Usage
				if source == nil {
					return nil
				}
				changed = changed || k.UsageLast == nil || k.UsageLast.Usage != usage
				if err := keyCompare(q, k, *source, usageReading{Usage: usage, At: int64(now), Cycle: row.Cycle}, waiting[k.ConnectionID], reported[k.ConnectionID]); err != nil {
					return err
				}
			}
			return connKeyPut(q, *k)
		})
	if changed { // the gateway starts its own count again at a new reading: calls until it hears of one are lost to least_used
		schedulePublish(ctx, "reconcile")
	}
	if reconcileErr == nil {
		reconcileErr = a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return usageProblems(q, observedKeys)
		})
	}
	for _, end := range report.Ends {
		if reason, _ := jsonAs[string](end.Unknown); usageProviderSilent(reason) {
			silent[end.Connection+": "+reason] = true
		} else if reason != "" {
			reason, _, _ = strings.Cut(reason, ":") // a network error may name an address
			unread[end.Connection+": "+reason] = true
		}
	}
	endsErr := a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error { return keyEnds(q, report.Ends, time.Now()) })
	if len(silent) > 0 {
		obs.From(ctx).Set("fleet.usage.no_answer", strings.Join(slices.Sorted(maps.Keys(silent)), "; "))
	}
	if len(unread) > 0 {
		coverageErr = errors.Join(coverageErr, fmt.Errorf("usage unavailable: %s", strings.Join(slices.Sorted(maps.Keys(unread)), "; ")))
	}
	return errors.Join(reconcileErr, endsErr, coverageErr)
}

// keyEnds saves the end day of each key that the gateway read. It keeps one Problem per connection with an active key
// that ends within 30 days. The day is part of the cause, so retiring that key closes it.
func keyEnds(q *Request, ends []usageReportKey, now time.Time) error {
	for _, end := range ends {
		k, err := connKeyForUpdate(q, "key:"+end.Key)
		if err != nil {
			return err
		}
		day := firstString(deref(end.ExpiresAt), "never")
		if k == nil || !isNull(end.Unknown) || deref(k.ExpiresAt) == day {
			continue
		}
		k.ExpiresAt = &day
		if err := connKeyPut(q, *k); err != nil {
			return err
		}
	}
	keys, err := connKeys(q, "")
	if err != nil {
		return err
	}
	problems := []Problem{}
	for _, k := range keys {
		day, err := time.Parse(time.DateOnly, deref(k.ExpiresAt))
		if err != nil || k.State != "active" || now.AddDate(0, 0, 30).Before(day) {
			continue
		}
		c, err := apiConnectionMaybe(q, "connection:"+k.ConnectionID)
		if err != nil {
			return err
		}
		if c != nil {
			problems = append(problems, Problem{Cause: "problem:connection:" + c.Name + ":key-end:" + *k.ExpiresAt, ProjectID: deref(c.ProjectID),
				Text: fmt.Sprintf("The key of connection %s ends on %s, the day that %s names. Projects that lose the connection then: %s. The owner renews it: make a new key at %s, add it to the connection, then retire this key.",
					c.Name, *k.ExpiresAt, c.Provider, firstString(strings.ReplaceAll(strings.Join(c.Access.Projects, ", "), "*", "all"), "none"), c.Provider)})
		}
	}
	return problemsSetObserved(q, "reconcile", "^problem:connection:.*:key-end:", problems, nil)
}

// usageProviderSilent: the provider itself does not answer now. The key says so and the next pass reads again; no change
// in Fleet helps, so it is no failure of the pass. A refused key or a changed reply stays one.
func usageProviderSilent(reason string) bool {
	return reason == "usage request timed out" || reason == "usage HTTP 429" || strings.HasPrefix(reason, "usage HTTP 5")
}

// keyCompare takes one reading of a key. A window runs to the first settled reading of a later UTC day. When a whole day has
// passed without a settled one, it ends at the next reading, and what moved in the interval before that edge is allowed for,
// once for all windows in a row: what they put down to their edges is carried on (usageCarry).
// A step against the direction of spending, or a new billing cycle, drops the open window without a comparison.
func keyCompare(q *Request, k *connKey, source contract.GatewayUsageSource, now usageReading, waiting bool, reported int) error {
	rc, last := keyReconcile{Since: now.At}, k.UsageLast
	if k.Reconcile != nil && k.Reconcile.Since != 0 { // a release before kept a sum without a window
		rc = *k.Reconcile
	}
	rc.At, rc.Unknown = jsonBytes(now.At), nil
	k.Reconcile, k.UsageLast = &rc, &now
	balance := valueOr(source.Balance)
	if balance && reported > 1 {
		unknown := "a balance does not say which of the connection's keys spent"
		rc = keyReconcile{At: rc.At, Unknown: &unknown}
		k.UsageStart, k.UsageLast = nil, nil
		return nil
	}
	recorded := func(from, until int64) (db.ConnRecordedRow, error) {
		of := db.ConnRecordedParams{Connection: k.ConnectionID, Fingerprint: &k.Fingerprint, Since: from, Until: until, Rounds: deref(source.Rounds)}
		if balance {
			of.Fingerprint = nil
		}
		return q.db().ConnRecorded(q.ctx(), of)
	}
	var end *usageReading
	if last != nil {
		step := now.Usage - last.Usage
		if balance {
			step = -step
		}
		since, err := recorded(last.At, now.At+1)
		if err != nil {
			return err
		}
		switch {
		case step < 0 || valueOr(now.Cycle) != valueOr(last.Cycle):
			k.UsageStart = nil
		case waiting: // the amount of a running job is not known, and it may be refunded
		default:
			edge := *last
			settled := step == 0 && since.Amount == 0
			if settled {
				k.UsageSettled = last.At
			} else {
				edge = now
				edge.Edge = step + since.Amount
			}
			if k.UsageStart == nil {
				k.UsageStart = &edge
			} else if edge.At/dayMs > k.UsageStart.At/dayMs && (settled || k.UsageSettled/dayMs < now.At/dayMs-1) {
				end = &edge
			}
		}
	}
	if end != nil {
		used := end.Usage - k.UsageStart.Usage
		if balance {
			used = -used
		}
		rc.From, rc.To, rc.ProviderDelta = k.UsageStart.At, end.At, &used
		rc.Allowed, rc.Earlier = k.UsageStart.Edge+end.Edge, k.UsageStart.Earlier
		rc.Edge, rc.Carry = end.Edge, k.UsageStart.Carry
		k.UsageStart = end
	}
	if rc.From == 0 {
		return nil
	}
	sum, err := recorded(rc.From, rc.To)
	if err != nil {
		return err
	}
	difference, earlier := math.Round((*rc.ProviderDelta-sum.Amount)*1e6)/1e6, rc.Earlier // amounts are fractions: no floating point noise
	beyond := math.Copysign(max(0, math.Abs(difference)-rc.Allowed), difference)
	carry := usageCarry{Edge: rc.Allowed - rc.Edge}
	if rc.Carry != nil {
		carry = *rc.Carry
	}
	own := difference
	carry.Sum = math.Round((carry.Sum+own-beyond)*1e6) / 1e6
	rc.Explained = rc.Allowed
	switch {
	case beyond == 0:
		difference = 0
	case sum.Rounded && math.Abs(earlier+beyond) <= 1:
		difference, earlier = 0, earlier+beyond
	case sum.Rounded:
		difference, earlier = difference+earlier, 0
	}
	switch {
	case difference != 0:
	case math.Abs(carry.Sum) > carry.Edge+rc.Edge: // use outside Fleet adds up, edge effects do not
		difference, rc.Explained = carry.Sum, carry.Edge+rc.Edge
	case own*carry.Reported > 0 && math.Abs(own) > max(rc.Allowed-rc.Edge, rc.Edge): // more than one edge moved, right after a difference: it goes on
		difference = own
	}
	carry.Reported = difference
	if difference != 0 {
		carry.Sum, carry.Edge = 0, rc.Edge
	}
	rc.Recorded, rc.Difference = &sum.Amount, &difference
	if k.UsageStart != nil && k.UsageStart.At == rc.To { // also when a late record changed the closed window
		k.UsageStart.Earlier, k.UsageStart.Carry = earlier, &carry
	}
	return nil
}

const dayMs = 24 * 60 * 60 * 1000

// usageProblems keeps one Problem per provider whose last closed window has a difference.
// Only current, comparable readings can clear a provider's Problem.
func usageProblems(q *Request, observedKeys map[string]bool) error {
	connections, err := apiConnectionAll(q)
	if err != nil {
		return err
	}
	parts, order := map[string][]string{}, []string{}
	unverified := map[string]bool{}
	for _, c := range connections {
		source := gatewayProviders[c.Provider].Usage
		if source == nil {
			continue
		}
		keys, err := connKeysList(q, &c.Name)
		if err != nil {
			return err
		}
		for _, k := range keys {
			if k.State != "active" && k.State != "disabled" {
				continue
			}
			rc := k.Reconcile
			if !observedKeys[k.ID] || rc == nil || rc.From == 0 || rc.Unknown != nil || rc.Difference == nil {
				unverified[usageCause+c.Provider] = true
			}
			if rc == nil || rc.From == 0 || valueOr(rc.Difference) == 0 || valueOr(source.Balance) && *rc.Difference < 0 {
				continue
			}
			what := "used outside Fleet or not counted"
			if valueOr(source.Balance) {
				what = "used outside Fleet, expired or not counted"
			}
			if *rc.Difference < 0 {
				what = "recorded by Fleet and not counted by the provider"
			}
			if parts[c.Provider] == nil {
				order = append(order, c.Provider)
			}
			stamp := func(ms int64) string { return time.UnixMilli(ms).UTC().Format("2006-01-02 15:04") }
			note := ""
			if rc.Explained > 0 {
				note = fmt.Sprintf("; up to %g of it may belong to the hours before or after", min(rc.Explained, math.Abs(*rc.Difference)))
			}
			if raw := *rc.ProviderDelta - *rc.Recorded; math.Abs(raw-*rc.Difference) > 1e-6 {
				note += fmt.Sprintf("; %g of it from the days before", math.Abs(*rc.Difference-raw))
			}
			parts[c.Provider] = append(parts[c.Provider], fmt.Sprintf("Key %.12s of %s: %g credits %s (provider %g, Fleet %g, %s to %s UTC%s).",
				k.Fingerprint, c.Name, math.Abs(*rc.Difference), what, *rc.ProviderDelta, *rc.Recorded, stamp(rc.From), stamp(rc.To), note))
		}
	}
	problems := []Problem{}
	for _, provider := range order {
		problem := Problem{Cause: usageCause + provider, RefreshText: true,
			Text: fmt.Sprintf("%s and Fleet count different usage. %s The next closed day without a difference closes this.", provider, strings.Join(parts[provider], " "))}
		problems = append(problems, problem)
		if open, err := q.db().ProblemOpenGet(q.ctx(), problem.Cause); err == nil && open.Text != problem.Text {
			if err := problemRaise(q, "reconcile", problem); err != nil {
				return err
			}
		}
	}
	return problemsSetObserved(q, "reconcile", "^"+usageCause, problems, unverified)
}

const usageCause = "problem:usage:"

func checkUsageReportCoverage(q *Request, rows []usageReportKey) error {
	reconcilable, err := usageReconcileConnections(q)
	if err != nil {
		return err
	}
	keys, err := q.db().ConnectionKeys(q.ctx(), nil)
	if err != nil {
		return err
	}
	reported := make(map[string]bool, len(rows))
	for _, row := range rows {
		reported["key:"+row.Key] = true
	}
	var missing error
	for _, key := range keys {
		if reconcilable[key.ConnectionID] && (key.State == "active" || key.State == "disabled") && !reported[key.ID] {
			missing = errors.Join(missing, fmt.Errorf("usage report omitted %s", key.ID))
		}
	}
	return missing
}

func usageReconcileConnections(q *Request) (map[string]bool, error) {
	connections, err := apiConnectionAll(q)
	if err != nil {
		return nil, err
	}
	reconcilable := make(map[string]bool, len(connections))
	for _, c := range connections {
		p := gatewayProviders[c.Provider]
		if p.Usage != nil && p.Usage.Path != "" && p.Usage.Field != "" {
			reconcilable[c.Name] = true
		}
	}
	return reconcilable, nil
}

// connReconcileMarkUnknown records a top-level /v1/usage failure on each reconcilable non-retired key while preserving
// any prior measurement fields.
func connReconcileMarkUnknown(ctx context.Context, a *App, reason string) error {
	at := jsonBytes(nowMs())
	reconcilable := map[string]bool{}
	a.usageReconcileCursor.unavailable = true
	defer func() { a.usageReconcileCursor.unavailable = false }()
	markErr := runPassItems(ctx, a, "reconcile", &a.usageReconcileCursor, 0, []string{GLOBAL},
		func(q *Request, _ *passCursor) ([]db.ConnectionKey, error) {
			var err error
			reconcilable, err = usageReconcileConnections(q)
			if err != nil {
				return nil, err
			}
			return q.db().ConnectionKeys(q.ctx(), nil)
		},
		func(k db.ConnectionKey) (int64, string) { return 0, k.ID },
		func(q *Request, listed db.ConnectionKey) error {
			k, err := connKeyForUpdate(q, listed.ID)
			if err != nil || k == nil || k.State == "retired" || (!reconcilable[k.ConnectionID] && k.Reconcile == nil) {
				return err
			}
			rc := keyReconcile{}
			if k.Reconcile != nil {
				rc = *k.Reconcile
			}
			rc.At, rc.Unknown = at, &reason
			k.Reconcile = &rc
			return connKeyPut(q, *k)
		})
	return errors.Join(errors.New(reason), markErr)
}

// gatewayCall: one in-process call through fleet-gateway (contract.GatewayCall). idempotent is the catalogue tool's
// flag: an edge 5xx (no gateway call id) on a tool that may not be repeated reads unknown. A tool the connection does
// not grant is recorded for the grants drift problem (grants.go).
func gatewayCall(ctx context.Context, token, connection, tool string, args any, idempotent bool) contract.CallLine {
	return gatewayCallTarget(ctx, gatewayTarget(token, idempotent), connection, tool, args)
}

func gatewayCallTarget(ctx context.Context, target contract.GatewayTarget, connection, tool string, args any) contract.CallLine {
	var span *obs.Span
	if connection == telegramConn && tool == "get_updates" {
		_, span = telegramPollStage(ctx, "gateway-call")
	}
	var admittedAt time.Time
	if span != nil {
		target.ObserveAdmission = func(at time.Time) { admittedAt = at }
	}
	line := contract.GatewayCall(ctx, target, connection, tool, jsonBytes(args))
	if span != nil {
		// The gateway clock supplies the admission timestamp. A missing reply or old gateway leaves it unknown.
		if admittedAt.IsZero() {
			span.Set("missing.gateway_admission", "unobserved")
		} else {
			span.Set("fleet.gateway_admitted_at", admittedAt.UTC().Format(time.RFC3339Nano))
		}
		if line.Outcome != contract.CallOutcomeOk {
			span.Outcome = obs.Error
			span.Set("fleet.gateway_outcome", string(line.Outcome))
		}
		span.End(nil)
	}
	grantRefused(connection, tool, line)
	return line
}

// gatewayTarget: the gateway as the coordinator calls it with token (through Cloudflare Access on an https URL).
func gatewayTarget(token string, idempotent bool) contract.GatewayTarget {
	t := contract.GatewayTarget{URL: gatewayURL(), Token: token, Idempotent: idempotent}
	if strings.HasPrefix(t.URL, "https://") {
		t.Header = cfAccessHeaders()
	}
	return t
}

func cfAccessHeaders() map[string]string {
	p := os.Getenv("FLEET_CF_ACCESS_FILE")
	if p == "" {
		h, _ := os.UserHomeDir()
		p = filepath.Join(h, ".config/fleet/cf-access-machine.env")
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	vals := map[string]string{}
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(strings.TrimPrefix(l, "export "))
		if k, v, ok := strings.Cut(l, "="); ok {
			vals[k] = strings.Trim(v, `'"`)
		}
	}
	out := map[string]string{}
	if v, ok := vals["CF_ACCESS_CLIENT_ID"]; ok {
		out["CF-Access-Client-Id"] = v
	}
	if v, ok := vals["CF_ACCESS_CLIENT_SECRET"]; ok {
		out["CF-Access-Client-Secret"] = v
	}
	return out
}

// usageClient reads a connection's usage at its provider.
var usageClient = obs.Client("provider", &http.Client{})
