package main

import (
	"context"
	"encoding/json"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// memoReads runs fn on a request whose repeated identical reads of the statements in memoStatements are answered once.
// Only a read transaction qualifies: it holds one RepeatableRead snapshot, so a repeated statement with the same
// arguments cannot return a different result, and it never outlives that transaction, so no caller sees another's rows.
// Any other request runs fn unchanged. A list that asks the same facts for each row (memoStatements) reads each once.
func memoReads[T any](q *Request, fn func(*Request) (T, error)) (T, error) {
	if txWrites(q.tx) {
		return fn(q)
	}
	return memoStill(q, memoStatements, fn)
}

// memoStill is memoReads for any transaction, a write one too: the caller states that fn writes nothing of what
// statements read.
func memoStill[T any](q *Request, statements []string, fn func(*Request) (T, error)) (T, error) {
	m := &memoTx{Tx: q.tx, statements: statements, hit: map[string]*memoResult{}, types: pgtype.NewMap()}
	defer moveEndHooks(m, q.tx)
	if st, ok := txLockStates.Load(q.tx); ok {
		txLockStates.Store(m, st)
		defer txLockStates.Delete(m)
	}
	sub := *q
	sub.tx = m
	return fn(&sub)
}

// genericPlans runs fn with the generic plans of its prepared statements. PostgreSQL otherwise plans a statement again on
// each of its first five runs on a connection, and TaskStallSignals on every run, which cost more than the reads
// themselves (T-FLT-1199). Use it only around reads of one task, run or card, whose plan does not depend on the values: a
// statement with optional filters over a whole table needs its custom plan. The pass over lost runs always leaves its
// filter empty and reads the few open runs, for which the custom plan reads every command. A write transaction runs fn
// unchanged.
func genericPlans[T any](q *Request, fn func() (T, error)) (T, error) {
	if _, registered := txLockStates.Load(q.tx); !registered || txWrites(q.tx) {
		return fn()
	}
	var none T
	was, err := q.db().TxPlanMode(q.ctx())
	if err != nil {
		return none, err
	}
	if err := q.db().TxSetPlanMode(q.ctx(), "force_generic_plan"); err != nil {
		return none, err
	}
	out, err := fn()
	if rerr := q.db().TxSetPlanMode(q.ctx(), was); rerr != nil && err == nil {
		err = rerr
	}
	return out, err
}

// memoStatements: the pure reads a list repeats per row: eligibility per question (measured in T-FLT-1190), a run's
// subscription in balance_summary, a project's setup in projects_view.
var memoStatements = []string{
	"-- name: TaskDeliveryProof ", "-- name: SystemSettingGet ", "-- name: TaskGet ", "-- name: TaskDeliveryForgeRefs ",
	"-- name: DefProjectAccess ", "-- name: DefRows ", "-- name: TaskQuestion ", "-- name: TaskAcceptanceExecution ",
	// The caller's identity reads each answer-authority check repeats per question (T-FLT-1199).
	"-- name: DefPerson ", "-- name: DefMembershipVersion ", "-- name: DefGrants ", "-- name: DefInitialMemberships ",
	"-- name: PersonGroupsForEmail ", "-- name: DefHeadTexts ",
	// The stall cards' pairs of identical checks (pending work, queued messages, the run and its problem).
	"-- name: TaskPendingWork ", "-- name: QueuedActiveMessages ", "-- name: ProblemIsOpen ", "-- name: ProblemGet ",
	"-- name: ExecutionByID ", "-- name: ExecutionActiveOfSession ",
	// The subscriptions with their quota links, per waiting run and per project.
	"-- name: AccountRows ", "-- name: AccountRowOf ", "-- name: AccountQuotaAliases ", "-- name: AccountBindingQuotaIdentity ",
	"-- name: BalanceLatestChange ", "-- name: AccountHostHarnessRefused ", "-- name: HostRecords ",
	// The recovery checks of the waiting Problems (problems_list): the caller's bot and the duties for each row, and
	// the task's facts for each action of a row.
	"-- name: BotDuties ", "-- name: ExecutionBotID ", "-- name: ExternalHandoffGet ",
	"-- name: TaskHasOpenBlockingQuestion ", "-- name: TaskHasOpenDependency ", "-- name: TaskPublishingStatusReceipts ",
	"-- name: RetainedPublishingDisplayHistory ", "-- name: TaskStallObservationSchedulesFields ", "-- name: TaskOriginalArtifacts ",
	"-- name: TaskBotAcceptance ", "-- name: TaskLivenessWakePending ", "-- name: DeliverySessionTasks ", "-- name: DeliverySourceTasks ",
	// A project's readiness judgement: the connections and hosts its repositories, roles and hosts repeat.
	"-- name: APIConnectionByID ", "-- name: APIConnections ", "-- name: ConnHasActiveKey ", "-- name: HostObservations ",
	"-- name: AccessGrantOfSite ",
	// The delivery, live check and acceptance facts that several actions of one Problem read (problem_get).
	"-- name: TaskDeliveryVerifiedAt ", "-- name: TaskLiveCheckAttestations ", "-- name: TaskLatestPublishedPR ",
	"-- name: TaskLatestVisualPublication ",
	"-- name: TaskOpenAcceptances ", "-- name: TaskDeliveryRejections ", "-- name: ArtTaskArtifactRules ",
	// Offer and gap recovery check the same installed result, including its later turns and owed originals.
	"-- name: TaskDeliveryPublisher ", "-- name: TaskDeliveryVerificationOwnsExecution ", "-- name: TaskDeliveryVerificationAttempts ",
	"-- name: TaskTurnsAfter ", "-- name: TaskExecutionHasDeletedRequiredOriginal ", "-- name: TaskHasEarlierRequiredOriginal ", "-- name: TaskEarlierRequiredOriginals ",
	"-- name: TaskAcceptanceArtifacts ", "-- name: ArtExecution ", "-- name: ArtOfExecution ",
	// The paused-owner retry control rechecks the same readiness and replay facts.
	"-- name: TaskRecoveryProblems ", "-- name: TaskHasActiveLinkedExecutions ", "-- name: TaskWakePendingReply ",
	"-- name: TaskReplyRecoveryBlocked ", "-- name: TaskReviewChangeState ", "-- name: SessionByID ",
	// Retry and fail can read the same retained change closure.
	"-- name: ForgeRetirementClosureTimes ",
}

// memoFacts: what project_readiness reads again and never writes, so a repeat is answered once also while it queues
// its host checks: definitions, people, connections and hosts.
var memoFacts = []string{
	"-- name: DefHeadTexts ", "-- name: DefPerson ", "-- name: DefMembershipVersion ", "-- name: DefGrants ",
	"-- name: DefInitialMemberships ", "-- name: PersonGroupsForEmail ", "-- name: APIConnectionByID ",
	"-- name: APIConnections ", "-- name: ConnHasActiveKey ", "-- name: HostRecords ", "-- name: HostObservations ",
	"-- name: HostKnown ", "-- name: HostRemovedByHostID ",
}

type memoResult struct {
	fields []pgconn.FieldDescription
	rows   [][][]byte
}

type memoTx struct {
	pgx.Tx
	mu         sync.Mutex
	statements []string
	hit        map[string]*memoResult
	// scope is the row scope this read set last, empty while it still has its first one: a statement answered under
	// another scope is another read, and one asked again under the same scope is not.
	scope string
	// A pgtype.Map initializes lazily and is not safe to share, so each request owns one.
	types *pgtype.Map
}

func (t *memoTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.HasPrefix(sql, "-- name: TxSetScope ") || strings.HasPrefix(sql, "-- name: DefSetScope ") {
		scope, err := json.Marshal(args)
		if err != nil {
			return pgconn.CommandTag{}, err
		}
		t.mu.Lock()
		t.scope = string(scope)
		t.mu.Unlock()
	}
	tag, err := t.Tx.Exec(ctx, sql, args...)
	if err == nil && strings.HasPrefix(sql, "ROLLBACK TO SAVEPOINT ") {
		// PostgreSQL restores the row scope saved at the savepoint. Discard the
		// memo so no read can be replayed under the scope the rollback replaced.
		t.mu.Lock()
		clear(t.hit)
		t.scope = ""
		t.mu.Unlock()
	}
	return tag, err
}

func (t *memoTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	key := ""
	for _, p := range t.statements {
		if strings.HasPrefix(sql, p) {
			if b, err := json.Marshal(args); err == nil {
				t.mu.Lock()
				key = t.scope + sql + string(b)
				t.mu.Unlock()
			}
			break
		}
	}
	if key == "" {
		return t.Tx.Query(ctx, sql, args...)
	}
	t.mu.Lock()
	r := t.hit[key]
	t.mu.Unlock()
	if r == nil {
		rows, err := t.Tx.Query(ctx, sql, args...)
		if err != nil {
			return nil, err
		}
		r = &memoResult{fields: slicesCloneFields(rows.FieldDescriptions())}
		for rows.Next() {
			row := make([][]byte, 0, len(r.fields))
			for _, v := range rows.RawValues() {
				if v == nil { // NULL stays nil; an empty value stays empty
					row = append(row, nil)
				} else {
					row = append(row, append([]byte{}, v...))
				}
			}
			r.rows = append(r.rows, row)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return &memoRows{res: &memoResult{}, err: err, pos: -1, types: t.types}, nil
		}
		t.mu.Lock()
		t.hit[key] = r
		t.mu.Unlock()
	}
	return &memoRows{res: r, pos: -1, types: t.types}, nil
}

func (t *memoTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	rows, err := t.Query(ctx, sql, args...)
	return &memoRow{rows: rows, err: err}
}

func slicesCloneFields(f []pgconn.FieldDescription) []pgconn.FieldDescription {
	return append([]pgconn.FieldDescription(nil), f...)
}

type memoRow struct {
	rows pgx.Rows
	err  error
}

// Scan reads the first row, as pgx.Row does; no row is pgx.ErrNoRows.
func (r *memoRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	defer r.rows.Close()
	if !r.rows.Next() {
		if err := r.rows.Err(); err != nil {
			return err
		}
		return pgx.ErrNoRows
	}
	return r.rows.Scan(dest...)
}

type memoRows struct {
	res    *memoResult
	pos    int
	err    error
	closed bool
	types  *pgtype.Map
}

func (r *memoRows) Close()                                       { r.closed = true }
func (r *memoRows) Err() error                                   { return r.err }
func (r *memoRows) CommandTag() pgconn.CommandTag                { return pgconn.NewCommandTag("SELECT") }
func (r *memoRows) FieldDescriptions() []pgconn.FieldDescription { return r.res.fields }
func (r *memoRows) Conn() *pgx.Conn                              { return nil }
func (r *memoRows) RawValues() [][]byte                          { return r.res.rows[r.pos] }

func (r *memoRows) Next() bool {
	if r.closed || r.pos+1 >= len(r.res.rows) {
		r.closed = true
		return false
	}
	r.pos++
	return true
}

func (r *memoRows) Scan(dest ...any) error {
	raw := r.res.rows[r.pos]
	if len(dest) != len(raw) {
		return pgx.ErrNoRows
	}
	for i, d := range dest {
		fd := r.res.fields[i]
		if err := r.types.Scan(fd.DataTypeOID, fd.Format, raw[i], d); err != nil {
			return err
		}
	}
	return nil
}

func (r *memoRows) Values() ([]any, error) {
	raw := r.res.rows[r.pos]
	out := make([]any, len(raw))
	for i, b := range raw {
		fd := r.res.fields[i]
		if b == nil {
			continue
		}
		t, ok := r.types.TypeForOID(fd.DataTypeOID)
		if !ok {
			out[i] = string(b)
			continue
		}
		v, err := t.Codec.DecodeValue(r.types, fd.DataTypeOID, fd.Format, b)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}
