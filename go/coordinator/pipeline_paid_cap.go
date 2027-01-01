// Hard maximum total paid amount for video-make pipeline_run requests (docs/contracts/pipeline-runtime.md).
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

const (
	paidCapMethodVideoMake = "video-make"
	paidCapUnitMaxPerCall  = "max_per_call"
	paidCapScale           = 6
	paidCapScaleFactor     = 1_000_000
)

var (
	paidCapAmountPattern  = regexp.MustCompile(`^(?:0|[1-9][0-9]{0,9})(?:\.[0-9]{1,6})?$`)
	numericDecimalPattern = regexp.MustCompile(`^(?:0|[1-9][0-9]*)(?:\.[0-9]+)?$`)
)

// parsedPaidCap is the canonical exact representation of a caller's maxPaid request.
type parsedPaidCap struct {
	Currency  string `json:"currency"`
	CapMicros int64  `json:"capMicros"`
}

// paidCapReservation is the pre-submission conservative upper bound reserved atomically with run creation.
type paidCapReservation struct {
	Currency       string
	CapMicros      int64
	ReservedMicros int64
	PriceIDs       []string
}

type paidCapEval struct {
	Status         contract.PipelinePaidCapStatus
	Pending        bool
	ReservedMicros int64
	ActualMicros   *int64
	KnownMinMicros int64
	Reason         string
}

// parsePaidCapRequest validates and canonicalizes maxPaid into exact currency and integer micro-units (10^-6).
func parsePaidCapRequest(cap *contract.PipelinePaidCap) (*parsedPaidCap, error) {
	if cap == nil {
		return nil, nil
	}
	if !currencyCode.MatchString(cap.Currency) {
		return nil, failCode(400, "maxPaid.currency must be a 3-letter uppercase ISO 4217 code", "cap:invalid-currency")
	}
	if !paidCapAmountPattern.MatchString(cap.Amount) {
		return nil, failCode(400, "maxPaid.amount must be a non-negative decimal string with up to 6 fractional digits", "cap:invalid-amount")
	}
	micros, err := parseDecimalMicros(cap.Amount, false)
	if err != nil {
		return nil, failCode(400, "maxPaid.amount is out of range", "cap:invalid-amount")
	}
	return &parsedPaidCap{Currency: cap.Currency, CapMicros: micros}, nil
}

// parseDecimalMicros parses a non-negative decimal string into exact integer micro-units (10^-6).
// When ceil is true, any non-zero fractional digit beyond the 6th decimal place rounds UP conservatively.
func parseDecimalMicros(s string, ceil bool) (int64, error) {
	if !numericDecimalPattern.MatchString(s) {
		return 0, fmt.Errorf("invalid decimal %q", s)
	}
	wholeStr, fracStr, _ := strings.Cut(s, ".")
	whole, err := strconv.ParseInt(wholeStr, 10, 64)
	if err != nil || whole < 0 || whole > (math.MaxInt64-paidCapScaleFactor)/paidCapScaleFactor {
		return 0, fmt.Errorf("decimal out of range %q", s)
	}
	var frac int64
	roundUp := false
	if len(fracStr) > 0 {
		if len(fracStr) > paidCapScale {
			if !ceil {
				return 0, fmt.Errorf("too many fractional digits in %q", s)
			}
			for i := paidCapScale; i < len(fracStr); i++ {
				if fracStr[i] != '0' {
					roundUp = true
					break
				}
			}
			fracStr = fracStr[:paidCapScale]
		}
		padded := fracStr + strings.Repeat("0", paidCapScale-len(fracStr))
		frac, err = strconv.ParseInt(padded, 10, 64)
		if err != nil {
			return 0, err
		}
	}
	total := whole*paidCapScaleFactor + frac
	if roundUp {
		if total == math.MaxInt64 {
			return 0, fmt.Errorf("decimal overflow %q", s)
		}
		total++
	}
	return total, nil
}

// formatMicros formats exact integer micro-units as a canonical decimal string without trailing fractional zeros.
func formatMicros(micros int64) string {
	if micros <= 0 {
		return "0"
	}
	whole := micros / paidCapScaleFactor
	frac := micros % paidCapScaleFactor
	if frac == 0 {
		return strconv.FormatInt(whole, 10)
	}
	fracStr := strings.TrimRight(fmt.Sprintf("%06d", frac), "0")
	return strconv.FormatInt(whole, 10) + "." + fracStr
}

// evaluatePipelinePaidCap computes the conservative enforceable upper bound for a capped video-make request.
// It refuses before submission whenever a hard maximum cannot be guaranteed.
func evaluatePipelinePaidCap(q *Request, projectID, methodID string, def *pipelineDef, cap *parsedPaidCap, now time.Time) (*paidCapReservation, error) {
	if cap == nil {
		return nil, nil
	}
	if methodID != paidCapMethodVideoMake || def == nil || def.ID != paidCapMethodVideoMake {
		return nil, failCode(400, "Hard paid cap is only supported for video-make", "cap:unsupported-method")
	}
	var reserved int64
	priceIDs := []string{}
	grant := mintRun{ProjectID: &projectID, DirectedBy: optStr(directorOf(q)), Step: true}
	for _, step := range def.Steps {
		switch step.Kind {
		case "script":
			continue
		case "agent":
			return nil, failCode(409, "Cannot guarantee maximum paid amount for agent step "+step.ID, "cap:unsupported-step")
		case "api":
			// A shared connection can be granted to this project by its holder
			// without exposing the connection row to the initiating person.
			conn, err := unscoped(q, func() (apiConnection, error) {
				conn, err := connNamed(q, step.Connection)
				if err != nil || !runConnectionAllowed(q, conn, grant) {
					return apiConnection{}, failCode(409, "Cannot guarantee maximum paid amount: connection "+step.Connection+" is unavailable", "cap:missing-price")
				}
				return conn, nil
			})
			if err != nil {
				return nil, err
			}
			tools := gatewayProviders[conn.Provider].Tools
			tool, ok := tools[step.Tool]
			if !ok {
				return nil, failCode(409, "Cannot guarantee maximum paid amount: tool "+step.Connection+"/"+step.Tool+" is unknown", "cap:missing-price")
			}
			if charge(tool) == contract.GatewayChargeFree {
				continue
			}
			if tool.Idempotent {
				return nil, failCode(409, "Cannot guarantee maximum paid amount: retriable paid tool "+step.Connection+"/"+step.Tool+" has unbounded retry cost", "cap:unbounded-retries")
			}
			if step.Mode == "job" {
				pollName := step.jobTool("job_status")
				pollTool, pollOK := tools[pollName]
				if !pollOK || pollTool.Method != "GET" || !pollTool.Idempotent || charge(pollTool) != contract.GatewayChargeFree {
					return nil, failCode(409, "Cannot guarantee maximum paid amount: job status tool "+step.Connection+"/"+pollName+" must be a free idempotent GET", "cap:unbounded-poll")
				}
			}
			subject := step.Connection + "/" + step.Tool
			entry, found, err := lookupFixedStepUpperBound(q, subject, tool.Unit, now)
			if err != nil {
				return nil, err
			}
			if !found {
				if tool.Unit == "tokens" {
					return nil, failCode(409, "Cannot guarantee maximum paid amount for "+subject+": variable token pricing has no guaranteed per-call upper bound", "cap:variable-price")
				}
				return nil, failCode(409, "Cannot guarantee maximum paid amount for "+subject+": missing price entry", "cap:missing-price")
			}
			if entry.Currency != cap.Currency {
				return nil, failCode(409, fmt.Sprintf("Cannot guarantee maximum paid amount for %s: price currency %s does not match cap currency %s", subject, entry.Currency, cap.Currency), "cap:currency-mismatch")
			}
			stepMicros, err := parseDecimalMicros(entry.Price, true)
			if err != nil {
				return nil, failCode(409, "Cannot guarantee maximum paid amount for "+subject+": invalid price entry", "cap:invalid-price")
			}
			if reserved > math.MaxInt64-stepMicros {
				return nil, failCode(409, "Cannot guarantee maximum paid amount: upper bound overflow", "cap:invalid-price")
			}
			reserved += stepMicros
			priceIDs = append(priceIDs, entry.ID)
		default:
			return nil, failCode(409, "Cannot guarantee maximum paid amount for step kind "+step.Kind, "cap:unsupported-step")
		}
	}
	if reserved > cap.CapMicros {
		return nil, failCode(409, fmt.Sprintf("Maximum paid amount %s %s is below conservative upper bound %s %s",
			formatMicros(cap.CapMicros), cap.Currency, formatMicros(reserved), cap.Currency), "cap:exceeded")
	}
	return &paidCapReservation{
		Currency:       cap.Currency,
		CapMicros:      cap.CapMicros,
		ReservedMicros: reserved,
		PriceIDs:       priceIDs,
	}, nil
}

// lookupFixedStepUpperBound finds a guaranteed per-call upper-bound price entry for a paid API step.
func lookupFixedStepUpperBound(q *Request, subject, toolUnit string, now time.Time) (db.PipelinePaidCapPriceLookupRow, bool, error) {
	units := []string{paidCapUnitMaxPerCall}
	if toolUnit == "requests" {
		units = append(units, "requests")
	}
	for _, unit := range units {
		row, err := q.db().PipelinePaidCapPriceLookup(q.ctx(), db.PipelinePaidCapPriceLookupParams{
			Subject: subject, Unit: unit, At: now,
		})
		if err == nil {
			return row, true, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return db.PipelinePaidCapPriceLookupRow{}, false, err
		}
	}
	return db.PipelinePaidCapPriceLookupRow{}, false, nil
}

// reservePipelinePaidCap atomically records the pre-spend reservation in the run-creation transaction.
func reservePipelinePaidCap(q *Request, run *runRecord, res *paidCapReservation) error {
	if res == nil {
		return nil
	}
	ids := res.PriceIDs
	if ids == nil {
		ids = []string{}
	}
	return q.db().PipelinePaidCapInsert(q.ctx(), db.PipelinePaidCapInsertParams{
		RunID:           run.ID,
		ProjectID:       run.project(),
		RequestID:       run.RequestID,
		Currency:        res.Currency,
		CapMicros:       res.CapMicros,
		ReservedMicros:  res.ReservedMicros,
		ReconcileReason: ptr("in_progress"),
		PriceIds:        jsonBytes(ids),
	})
}

// enforcePipelinePaidCapBeforeHandoff verifies an active, bounded reservation before handing off a paid API step.
func enforcePipelinePaidCapBeforeHandoff(q *Request, run *runRecord, stepIndex int, connection, tool string) error {
	capRow, err := q.db().PipelinePaidCapGet(q.ctx(), run.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // uncapped run
	}
	if err != nil {
		return err
	}
	if capRow.Status != string(contract.PipelinePaidCapStatusReserved) || capRow.ReservedMicros > capRow.CapMicros {
		return failCode(409, "Pipeline paid cap reservation is not active", "cap:not-reserved")
	}
	if stepIndex < 0 || stepIndex >= len(run.Definition.Steps) {
		return failCode(409, "Pipeline paid cap step out of range", "cap:not-reserved")
	}
	if run.PipelineID != paidCapMethodVideoMake || run.Definition.ID != paidCapMethodVideoMake {
		return failCode(409, "Hard paid cap is only supported for video-make", "cap:unsupported-method")
	}
	return nil
}

// pipelinePaidCapView computes the read-only paid-cap status and reconciliation view for pipeline_get / pipeline_run.
func pipelinePaidCapView(q *Request, runID string) (*contract.PipelinePaidCapView, error) {
	capRow, err := q.db().PipelinePaidCapGet(q.ctx(), runID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	run, err := getRun(q, runID)
	if err != nil || run == nil {
		return nil, err
	}
	rows, err := q.db().PipelinePaidCapSpendRows(q.ctx(), runID)
	if err != nil {
		return nil, err
	}
	ev := evaluatePaidCapState(q, capRow, run, rows)
	return paidCapViewOf(capRow, ev), nil
}

// reconcilePipelinePaidCap persists the reconciled paid-cap state when a run ends or a gateway call is accounted.
func reconcilePipelinePaidCap(q *Request, runID string) error {
	capRow, err := q.db().PipelinePaidCapGet(q.ctx(), runID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	run, err := getRun(q, runID)
	if err != nil || run == nil {
		return err
	}
	rows, err := q.db().PipelinePaidCapSpendRows(q.ctx(), runID)
	if err != nil {
		return err
	}
	ev := evaluatePaidCapState(q, capRow, run, rows)
	var reason *string
	if ev.Reason != "" {
		reason = ptr(ev.Reason)
	}
	return q.db().PipelinePaidCapReconcile(q.ctx(), db.PipelinePaidCapReconcileParams{
		RunID:           runID,
		ReservedMicros:  ev.ReservedMicros,
		ActualMicros:    ev.ActualMicros,
		KnownMinMicros:  ev.KnownMinMicros,
		Status:          string(ev.Status),
		ReconcileReason: reason,
	})
}

// reconcilePipelinePaidCapForStep updates a capped pipeline run after a tool_run under one of its steps is recorded.
func reconcilePipelinePaidCapForStep(q *Request, stepExecutionID string) error {
	if stepExecutionID == "" {
		return nil
	}
	runID, err := q.db().PipelinePaidCapRunOfStep(q.ctx(), stepExecutionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return reconcilePipelinePaidCap(q, runID)
}

// evaluatePaidCapState reconciles a capped run's reservation against its step dispatch state and authoritative receipts.
func evaluatePaidCapState(q *Request, capRow db.PipelinePaidCap, run *runRecord, rows []db.PipelinePaidCapSpendRowsRow) paidCapEval {
	paidSteps := map[string]int{}
	for i, def := range run.Definition.Steps {
		if def.Kind != "api" {
			continue
		}
		isFree := false
		if conn, err := connNamed(q, def.Connection); err == nil {
			if tool, ok := gatewayProviders[conn.Provider].Tools[def.Tool]; ok && charge(tool) == contract.GatewayChargeFree {
				isFree = true
			}
		}
		if !isFree {
			paidSteps[run.row(i)] = i
		}
	}

	handedOffSteps := map[string]bool{}
	anyUnconfirmed := run.Observation == "unconfirmed"
	for stepRow, i := range paidSteps {
		entry := run.entry(i)
		phase := dispatchPhase(entry)
		if phase == contract.PipelineDispatchPhaseHandedOff || phase == contract.PipelineDispatchPhaseSettled {
			handedOffSteps[stepRow] = true
		}
		if phase == contract.PipelineDispatchPhaseHandedOff {
			anyUnconfirmed = true
		}
		if i < len(run.Steps) && run.Steps[i].Observation == "unconfirmed" {
			anyUnconfirmed = true
		}
	}

	type callGroup struct {
		stepRow     string
		callOutcome string
		observation string
		freeCall    bool
		rows        []db.PipelinePaidCapSpendRowsRow
	}
	groups := map[string]*callGroup{}
	var order []string
	for _, r := range rows {
		if _, isPaidStep := paidSteps[r.StepExecutionID]; !isPaidStep {
			continue
		}
		g, ok := groups[r.ID]
		if !ok {
			g = &callGroup{
				stepRow:     r.StepExecutionID,
				callOutcome: r.CallOutcome,
				observation: r.Observation,
				freeCall:    r.FreeCall,
			}
			groups[r.ID] = g
			order = append(order, r.ID)
		}
		g.rows = append(g.rows, r)
	}

	var measuredMicros, estimatedMicros int64
	stepHasMeasured := map[string]bool{}
	paidCallCount := 0
	hasUnknownOutcome := false
	hasMissingReceipt := false
	hasEstimatedOnly := false
	hasUnpriced := false
	hasCurrencyMismatch := false

	for _, id := range order {
		g := groups[id]
		hasAnySpendRow := false
		for _, r := range g.rows {
			if r.CostBasis != "" || r.Amount != "" || r.Unpriced > 0 {
				hasAnySpendRow = true
				break
			}
		}
		// Skip free job-poll reads that carry no charge or unpriced gap.
		if g.freeCall && !hasAnySpendRow {
			continue
		}
		paidCallCount++
		handedOffSteps[g.stepRow] = true
		if g.callOutcome == string(contract.CallOutcomeUnknown) || g.observation == "unconfirmed" {
			hasUnknownOutcome = true
		}
		callHasMeasured := false
		for _, r := range g.rows {
			if r.Unpriced > 0 {
				hasUnpriced = true
			}
			if r.CostBasis == "" || r.Amount == "" {
				hasMissingReceipt = true
				continue
			}
			if r.Currency != capRow.Currency {
				hasCurrencyMismatch = true
				continue
			}
			amt, err := parseDecimalMicros(r.Amount, true)
			if err != nil {
				hasMissingReceipt = true
				continue
			}
			switch r.CostBasis {
			case string(contract.ResourceBasisMeasured):
				measuredMicros += amt
				callHasMeasured = true
			case string(contract.ResourceBasisEstimated):
				estimatedMicros += amt
				hasEstimatedOnly = true
			default:
				hasMissingReceipt = true
			}
		}
		if callHasMeasured {
			stepHasMeasured[g.stepRow] = true
		}
	}

	knownMin := measuredMicros + estimatedMicros
	anyHandedOff := len(handedOffSteps) > 0

	// In-flight run: keep full conservative upper bound reserved.
	if !executionEnds(run.State) {
		reason := "in_progress"
		if anyHandedOff {
			reason = "awaiting_receipt"
		}
		return paidCapEval{
			Status:         contract.PipelinePaidCapStatusReserved,
			Pending:        true,
			ReservedMicros: capRow.ReservedMicros,
			ActualMicros:   nil,
			KnownMinMicros: knownMin,
			Reason:         reason,
		}
	}

	// Ended run with provably zero paid dispatch: finalize at exact 0 and release reservation.
	if !anyHandedOff && !hasUnknownOutcome && paidCallCount == 0 {
		zero := int64(0)
		return paidCapEval{
			Status:         contract.PipelinePaidCapStatusFinalized,
			Pending:        false,
			ReservedMicros: 0,
			ActualMicros:   &zero,
			KnownMinMicros: 0,
			Reason:         "no_paid_dispatch",
		}
	}

	allHandedOffMeasured := true
	for stepRow := range handedOffSteps {
		if !stepHasMeasured[stepRow] {
			allHandedOffMeasured = false
			break
		}
	}

	// Ended run with complete authoritative measured receipts in the cap currency: finalize and release reservation.
	if !anyUnconfirmed && !hasUnknownOutcome && !hasMissingReceipt && !hasUnpriced && !hasEstimatedOnly && !hasCurrencyMismatch && allHandedOffMeasured {
		actual := measuredMicros
		return paidCapEval{
			Status:         contract.PipelinePaidCapStatusFinalized,
			Pending:        false,
			ReservedMicros: 0,
			ActualMicros:   &actual,
			KnownMinMicros: actual,
			Reason:         "",
		}
	}

	// Otherwise: unknowns, estimates, or missing receipts stay unfinalized and keep the upper bound reserved.
	reason := "missing_receipt"
	switch {
	case anyUnconfirmed || hasUnknownOutcome:
		reason = "unknown_provider_outcome"
	case hasCurrencyMismatch:
		reason = "currency_mismatch"
	case hasUnpriced:
		reason = "unpriced_parts"
	case hasEstimatedOnly:
		reason = "estimated_only"
	}
	return paidCapEval{
		Status:         contract.PipelinePaidCapStatusUnfinalized,
		Pending:        true,
		ReservedMicros: capRow.ReservedMicros,
		ActualMicros:   nil,
		KnownMinMicros: knownMin,
		Reason:         reason,
	}
}

func paidCapViewOf(capRow db.PipelinePaidCap, ev paidCapEval) *contract.PipelinePaidCapView {
	v := &contract.PipelinePaidCapView{
		Currency:       capRow.Currency,
		MaxAmount:      formatMicros(capRow.CapMicros),
		Status:         ev.Status,
		Pending:        ev.Pending,
		ReservedAmount: formatMicros(ev.ReservedMicros),
	}
	if ev.Status == contract.PipelinePaidCapStatusFinalized && ev.ActualMicros != nil {
		v.FinalizedAmount = ptr(formatMicros(*ev.ActualMicros))
		v.KnownMinAmount = ptr(formatMicros(*ev.ActualMicros))
	} else if ev.KnownMinMicros > 0 {
		v.KnownMinAmount = ptr(formatMicros(ev.KnownMinMicros))
	}
	if ev.Reason != "" {
		v.Reason = ptr(ev.Reason)
	}
	return v
}

// paidCapSignatureValue encodes the canonical cap for pipelineSignature so identical amounts match and changed caps 409.
func paidCapSignatureValue(cap *parsedPaidCap) json.RawMessage {
	if cap == nil {
		return nil
	}
	return jsonBytes(cap)
}
