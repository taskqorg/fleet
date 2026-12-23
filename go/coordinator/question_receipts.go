package main

import "fleet/coordinator/db"

func answerReceipts(q *Request, ids []string) (map[string]db.QuestionAnswerReceiptsRow, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	defer q.questionListTiming.start(questionListDeliveryContext)()
	rows, err := q.db().QuestionAnswerReceipts(q.ctx(), ids)
	receipts := make(map[string]db.QuestionAnswerReceiptsRow, len(rows))
	for _, row := range rows {
		if row.WaitingRun != "" && row.DeliveredAt == nil { // Status is the wait detail of the reply's run
			var err error
			if row.Status, err = viewerRunWait(q, row.WaitingRun, row.Status); err != nil {
				return nil, err
			}
		}
		receipts[row.ID] = row
	}
	return receipts, err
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
