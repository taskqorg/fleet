package contract

import (
	"encoding/json"
	"os"
	"testing"
)

type secretCase struct {
	Shape string `json:"shape"`
	Text  string `json:"text"`
	Want  string `json:"want"`
}

// The same cases run against the capture service (host-capture-output.py) in tests/ui/host-capture.test.py.
func TestRedactSecretsSharedShapes(t *testing.T) {
	raw, err := os.ReadFile("../../deploy/design-verifier/secret-patterns.cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []secretCase
	if err := json.Unmarshal(raw, &cases); err != nil || len(cases) == 0 {
		t.Fatalf("cases: %v", err)
	}
	for _, c := range cases {
		t.Run(c.Shape, func(t *testing.T) {
			if got := RedactSecrets(c.Text); got != c.Want {
				t.Fatalf("RedactSecrets(%q) = %q, want %q", c.Text, got, c.Want)
			}
		})
	}
}

// The executor's embedded patterns are the guest's file byte for byte.
func TestSecretPatternsMatchTheGuestFile(t *testing.T) {
	guest, err := os.ReadFile("../../deploy/design-verifier/secret-patterns.txt")
	if err != nil {
		t.Fatal(err)
	}
	if string(guest) != secretPatternsText {
		t.Fatal("go/contract/secret_patterns.txt differs from deploy/design-verifier/secret-patterns.txt: run go generate ./contract")
	}
}
