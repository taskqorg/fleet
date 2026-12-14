package projectpublisher

import (
	"errors"
	"testing"
)

func TestTransientProviderError(t *testing.T) {
	for msg, want := range map[string]bool{
		"publisher-provider-unavailable":   true,
		"publisher-provider-rate-limited":  true,
		"publisher-provider-http-503":      true,
		"publisher-provider-http-404":      false, // the installation or repository is gone: a refusal
		"publisher-provider-http-401":      false,
		"publisher-provider-reply-invalid": true, // a cut or garbled 2xx body says nothing about the installation
	} {
		if got := transientProviderError(errors.New(msg)); got != want {
			t.Errorf("%s = %v, want %v", msg, got, want)
		}
	}
	if transientProviderError(nil) {
		t.Fatal("nil error is transient")
	}
}

// T-FLT-1066: inconclusive provider answers stay distinct from refusals; a 401 on the App JWT or a token mint is a refusal.
func TestProviderAnswerClasses(t *testing.T) {
	for _, m := range []string{"publisher-provider-unavailable", "publisher-provider-rate-limited", "publisher-provider-reply-invalid",
		"publisher-provider-http-408", "publisher-provider-http-429", "publisher-provider-http-503"} {
		if !transientProviderError(errors.New(m)) {
			t.Errorf("%s must be inconclusive", m)
		}
	}
	for _, m := range []string{"publisher-provider-http-401", "publisher-provider-http-404"} {
		if transientProviderError(errors.New(m)) {
			t.Errorf("%s must not be inconclusive", m)
		}
	}
	if got := refusalOr(errors.New("publisher-provider-http-401"), "publisher-app-identity-unverified"); got.Error() != "publisher-installation-binding-unverified" {
		t.Errorf("401 = %v, want the refusal reason", got)
	}
	if got := refusalOr(errors.New("publisher-provider-http-503"), "publisher-installation-token-unverified"); got.Error() != "publisher-provider-http-503" {
		t.Errorf("503 = %v, want the transient reason kept", got)
	}
	if got := refusalOr(nil, "publisher-app-identity-unverified"); got.Error() != "publisher-app-identity-unverified" {
		t.Errorf("mismatch = %v, want the unverified reason", got)
	}
	if !InconclusiveReason("publisher-provider-rate-limited") || InconclusiveReason("publisher-app-visibility-unverified") {
		t.Error("InconclusiveReason misclassifies")
	}
}
