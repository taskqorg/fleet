package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"fleet/contract"
	"fleet/githubapp"
)

// Exercise the owner operation and durable boundaries: the value is encrypted
// on disk, the kind survives snapshot projection, and a mint failure becomes a
// Problem with its cause while the key remains eligible for recovery.
func TestGitHubAppConnectionKey(t *testing.T) {
	e := openTestCoordinator(t, false)
	root := t.TempDir()
	t.Setenv("FLEET_SECRET_DIR", root)
	t.Setenv("FLEET_GATEWAY_URL", "http://127.0.0.1:1")

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	value := githubapp.Prefix + "123:456:" + base64.StdEncoding.EncodeToString(pemKey)
	h := e.ownerHeaders()
	const name = "github-taskqorg"
	var connection contract.ConnectionView
	e.opInto(t, "connections_create", doc{"name": name, "provider": "github"}, h, &connection)
	var personal, appKey connKey
	e.opInto(t, "connections_key_add", doc{"connection": name, "value": "invented-personal-token"}, h, &personal)
	e.opInto(t, "connections_key_add", doc{"connection": name, "value": value}, h, &appKey)
	if personal.Kind != nil || deref(appKey.Kind) != githubapp.Kind || appKey.Fingerprint != fingerprint(value) {
		t.Fatal("unexpected credential kind or fingerprint")
	}
	stored, err := os.ReadFile(filepath.Join(root, "connections", name, appKey.Fingerprint))
	if err != nil {
		t.Fatal(err)
	}
	sealed := strings.TrimSpace(string(stored))
	if !strings.HasPrefix(sealed, githubapp.SealedPrefix) || strings.Contains(sealed, value) {
		t.Fatal("the App key was not sealed on disk")
	}
	cleartext, err := githubapp.Open(root, appKey.Fingerprint, sealed)
	if err != nil || cleartext != value {
		t.Fatal("the App credential did not decrypt")
	}
	if _, err := githubapp.Open(root, personal.Fingerprint, sealed); err == nil {
		t.Fatal("an App credential decrypted under a different fingerprint")
	}

	err = e.appStore.Read(e.ctx, nil, func(q *Request) error {
		routed, _, keyed, err := githubConnectionOf(q, "TaskQOrg")
		if err != nil {
			return err
		}
		if routed != name || !keyed {
			t.Error("the owner-specific connection was not eligible")
		}
		snapshot, err := connSnapshot(q)
		if err != nil {
			return err
		}
		if strings.Contains(string(jsonBytes(snapshot)), value) ||
			!slices.ContainsFunc(snapshot.Connections[name].Keys, func(k contract.GatewayKey) bool {
				return k.Id == appKey.Fingerprint && k.State == "active" && deref(k.Kind) == githubapp.Kind
			}) {
			t.Error("snapshot did not publish only the App key metadata")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	cause := activeKeyProblemCause(appKey.Fingerprint)
	message := "GitHub refused the installation token request with HTTP 403"
	started := nowMs()
	line := contract.CallLine{Connection: name, KeyFingerprint: &appKey.Fingerprint, StartedAt: started,
		Outcome: contract.CallOutcomeError, KeyProblem: &contract.CallKeyProblem{Key: appKey.Fingerprint, Status: 403, Message: message}}
	observe := func(line contract.CallLine) {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error { return connObserveKey(q, line) }); err != nil {
			t.Fatal(err)
		}
	}
	observe(line)
	var problem contract.ProblemGetReply
	e.opInto(t, "problem_get", doc{"cause": cause}, h, &problem)
	if problem.Problem.State != "open" || !strings.Contains(problem.Problem.Text, message) {
		t.Fatal("the open key Problem did not name the mint failure")
	}
	observe(contract.CallLine{Connection: name, KeyFingerprint: &appKey.Fingerprint, StartedAt: started + 1, Outcome: contract.CallOutcomeOk})
	e.opInto(t, "problem_get", doc{"id": problem.Problem.Id}, h, &problem)
	if problem.Problem.State != "closed" {
		t.Fatal("successful recovery did not close the key Problem")
	}
}
