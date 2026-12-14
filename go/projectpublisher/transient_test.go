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
		"publisher-provider-reply-invalid": false,
	} {
		if got := transientProviderError(errors.New(msg)); got != want {
			t.Errorf("%s = %v, want %v", msg, got, want)
		}
	}
	if transientProviderError(nil) {
		t.Fatal("nil error is transient")
	}
}
