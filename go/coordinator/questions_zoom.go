package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"io"
	"time"

	"fleet/contract"
)

func signQuestionsZoom(ticket contract.HeavyCommandTicket, host, execution string, launch contract.QuestionsZoomLaunch, now time.Time) (contract.QuestionsZoomReceipt, error) {
	var receipt contract.QuestionsZoomReceipt
	unavailable := fail(503, "Questions zoom signer unavailable")
	fd, err := openQuestionsZoomCredential()
	if err != nil {
		return receipt, unavailable
	}
	defer fd.Close()
	info, err := fd.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return receipt, unavailable
	}
	raw, err := io.ReadAll(io.LimitReader(fd, 128))
	defer clear(raw)
	var seed [ed25519.SeedSize]byte
	defer clear(seed[:])
	encoded := bytes.TrimSpace(raw)
	if err != nil || len(encoded) != hex.EncodedLen(len(seed)) {
		return receipt, unavailable
	}
	if _, err := hex.Decode(seed[:], encoded); err != nil {
		return receipt, unavailable
	}
	receipt = contract.QuestionsZoomReceipt{Ticket: ticket, Host: host, Execution: execution, Launch: launch,
		ExpiresAt: now.Add(contract.QuestionsZoomReceiptTTL).UnixMilli()}
	key := ed25519.NewKeyFromSeed(seed[:])
	receipt.Signature = hex.EncodeToString(ed25519.Sign(key, receipt.SigningMessage()))
	clear(key)
	return receipt, nil
}
