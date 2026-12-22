package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

// Requirement: a callback's X-Fleet-Signature is the hex HMAC-SHA256 of the exact body with the app's callback secret,
// and the body names the run and its end, never its result. Risk: an app cannot verify a callback, or one leaks
// personal result fields.
func TestAppCallbackSignature(t *testing.T) {
	end := int64(1764200000000)
	body := jsonBytes(appCallbackBody{RunID: "run-1", RequestID: "r-1", State: "succeeded", FinishedAt: &end})
	if string(body) != `{"runId":"run-1","requestId":"r-1","state":"succeeded","finishedAt":1764200000000}` {
		t.Fatalf("body %s", body)
	}
	m := hmac.New(sha256.New, []byte("fcs_secret"))
	m.Write(body)
	if got, want := appCallbackSign("fcs_secret", body), "sha256="+hex.EncodeToString(m.Sum(nil)); got != want {
		t.Fatalf("signature %s, want %s", got, want)
	}
	if appCallbackSign("fcs_other", body) == appCallbackSign("fcs_secret", body) {
		t.Fatalf("the signature does not depend on the secret")
	}
}
