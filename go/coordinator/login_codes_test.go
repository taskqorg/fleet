package main

import (
	"testing"
	"time"

	"fleet/contract"
)

func TestAccountLoginCodeExpired(t *testing.T) {
	a := &App{}
	key := loginBindingKey{"windows", "fixture", "claude"}
	a.observeLoginPrompt(key, key.host, contract.AccountLoginPrompt{
		StartedAt: time.Now().Add(-contract.AccountLoginWindow - time.Second).UnixMilli(),
		State:     "waiting", NeedsCode: ptr(true),
	})
	if err := a.submitLoginCode(key, nil, "invented-expired-code"); err == nil {
		t.Fatal("expired login was allowed to receive a code")
	}
}
