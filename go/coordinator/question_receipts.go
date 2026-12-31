package main

import "fleet/coordinator/db"

func answerReceipts(q *Request, ids []string) (map[string]db.QuestionAnswerReceiptsRow, error) {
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
	receipts := make(map[string]db.QuestionAnswerReceiptsRow, len(rows))
	for _, row := range rows {
		receipts[row.ID] = row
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

func answerDelivery(receipt db.QuestionAnswerReceiptsRow) string {
	if receipt.DeliveredAt != nil {
		return "delivered to " + receipt.Agent + " " + receipt.DeliveredAt.UTC().Format("15:04 UTC")
	}
	switch receipt.Status {
	case "read by asking session", "design selection advances implementation", "decision recorded":
		return receipt.Status
	default:
		return "waiting: " + receipt.Status
	}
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
		}
	}
	return nil
}
