package main

import (
	"bytes"
	"encoding/json"
	"strings"
)

// meshyV2BalanceEvidence omits account metadata and other provider fields.
func meshyV2BalanceEvidence(a *answer) *answer {
	balance := meshyBalance(a.body)
	if balance == nil {
		return refusal(502, "error", "provider-body", "Meshy did not return a single nonnegative integer v2 balance")
	}
	a.body, _ = json.Marshal(struct {
		Balance json.RawMessage `json:"balance"`
	}{balance})
	return a
}

func meshyBalance(data []byte) json.RawMessage {
	if !json.Valid(data) {
		return nil
	}
	// Inspect member names before decoding so a repeated balance cannot be collapsed by a map or struct.
	dec := json.NewDecoder(bytes.NewReader(data))
	if first, _ := dec.Token(); first != json.Delim('{') {
		return nil
	}
	var balance json.RawMessage
	for dec.More() {
		name, _ := dec.Token() // the validated object has a string key here
		var value json.RawMessage
		_ = dec.Decode(&value)
		key := name.(string)
		if !strings.EqualFold(key, "balance") {
			continue
		}
		if key != "balance" || balance != nil || bytes.IndexFunc(value, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
			return nil
		}
		balance = value
	}
	return balance
}
