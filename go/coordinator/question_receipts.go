package main

import (
	"encoding/json"
	"errors"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

type answerReceiptRow struct {
	db.QuestionAnswerReceiptsRow
	locale string
}

func answerReceipts(q *Request, ids []string) (map[string]answerReceiptRow, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	defer q.questionListTiming.start(questionListDeliveryContext)()
	rows, err := q.db().QuestionAnswerReceipts(q.ctx(), ids)
	if err != nil {
		return nil, err
	}
	if scopeOf(q.person) != nil {
		if err := redactAnswerReceiptWaits(q, rows); err != nil {
			return nil, err
		}
	}
	var locale string
	if len(rows) > 0 && q.person != nil {
		person, err := q.db().TelegramPersonGet(q.ctx(), q.person.Email)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		locale = person.Language
	}
	receipts := make(map[string]answerReceiptRow, len(rows))
	for _, row := range rows {
		receipts[row.ID] = answerReceiptRow{QuestionAnswerReceiptsRow: row, locale: locale}
	}
	return receipts, nil
}

// Read the waiting runs under the caller's RLS scope before composing their public wait reasons.
func redactAnswerReceiptWaits(q *Request, receipts []db.QuestionAnswerReceiptsRow) error {
	var ids []string
	for _, r := range receipts {
		if r.WaitingRun != "" && r.DeliveredAt == nil {
			ids = append(ids, r.WaitingRun)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := q.db().ExecutionsByID(q.ctx(), ids)
	if err != nil {
		return err
	}
	runs := make(map[string]db.Execution, len(rows))
	for _, row := range rows {
		runs[row.ID] = row
	}
	for i := range receipts {
		r := &receipts[i]
		if r.WaitingRun == "" || r.DeliveredAt != nil {
			continue
		}
		run, ok := runs[r.WaitingRun]
		if !ok {
			return errNotFound
		}
		e, err := executionAs[dispatchExecution](run)
		if err != nil {
			return err
		}
		r.Status = viewerExecutionWait(q, e, r.Status)
	}
	return nil
}

func answerDelivery(receipt answerReceiptRow) string {
	if receipt.DeliveredAt != nil {
		return "delivered to " + receipt.Agent + " " + receipt.DeliveredAt.UTC().Format("15:04 UTC")
	}
	if receipt.DeliveryEnded {
		return "not delivered: " + receipt.Status
	}
	switch receipt.Status {
	case "read by asking session", "design selection advances implementation", "decision recorded":
		return receipt.Status
	default:
		return "waiting: " + receipt.Status
	}
}

func questionReceiptView(row answerReceiptRow) *contract.QuestionAnswerReceipt {
	var stored storedQuestionReceipt
	_ = json.Unmarshal(row.Receipt, &stored)
	v := &contract.QuestionAnswerReceipt{
		Locale: optStr(row.locale), Channel: optStr(stored.Channel), OnBehalfOf: optStr(stored.OnBehalfOf), ReworkNote: optStr(row.ReworkNote),
	}
	if stored.Channel == "" || stored.Channel == "telegram" || stored.Channel == "unknown" {
		v.AgentParticipationUnknown = ptr(true)
	}
	if row.ChannelUpdateFailed {
		v.ChannelUpdateFailed = ptr(true)
	}
	switch {
	case row.Status == "read by asking session":
		v.DeliveryState = "read"
	case row.DeliveredAt != nil:
		v.DeliveryState = "delivered"
		v.DeliveredAt = optTime(row.DeliveredAt)
		v.Recipient = optStr(firstString(row.Recipient, row.Agent))
	case row.Status == "design selection advances implementation" || row.Status == "decision recorded":
		v.DeliveryState = "recorded"
	case row.DeliveryEnded:
		v.DeliveryState = "undelivered"
		v.WaitReason = optStr(row.Status)
	case row.Status == "delivery state unavailable":
		v.DeliveryState = "unknown"
	default:
		v.DeliveryState = "pending"
		v.WaitReason = optStr(row.Status)
	}
	return v
}

func attachAnswerReceipts(q *Request, blocks []threadBlock) error {
	var ids []string
	for _, block := range blocks {
		if block.text("kind") == "question" && block.text("state") == "answered" {
			ids = append(ids, block.text("questionId"))
		}
	}
	receipts, err := answerReceipts(q, ids)
	if err != nil {
		return err
	}
	for _, block := range blocks {
		if block.text("kind") != "question" {
			continue
		}
		if receipt, ok := receipts[block.text("questionId")]; ok {
			block["reworkNote"] = jsonBytes(receipt.ReworkNote)
			block["answerDelivery"] = jsonBytes(answerDelivery(receipt))
			block["answerReceipt"] = jsonBytes(questionReceiptView(receipt))
		}
	}
	return nil
}
