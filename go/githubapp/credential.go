// Package githubapp handles credentials for Fleet's GitHub read connections.
package githubapp

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"strconv"
	"strings"
	"time"
)

const Kind = "github-app"

// The space also makes legacy coordinators reject the bundle as a personal token.
const Prefix = Kind + ": "

type Credential struct {
	appID          string
	InstallationID string
	key            *rsa.PrivateKey
}

func Parse(value string) (*Credential, error) {
	payload, ok := strings.CutPrefix(value, Prefix)
	parts := strings.SplitN(payload, ":", 3)
	if !ok || len(parts) != 3 || len(value) > 16384 || !validID(parts[0]) || !validID(parts[1]) {
		return nil, errors.New("Expected a GitHub App credential with an App ID, installation ID and encoded PEM key")
	}
	// These Apps belong to separate services and have write permissions.
	if parts[0] == "5963672" || parts[0] == "5962560" || parts[1] == "186749078" || parts[1] == "186718702" {
		return nil, errors.New("Use a dedicated GitHub App for reads")
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(parts[2])
	if err == nil {
		block, rest := pem.Decode(raw)
		if block != nil && len(bytes.TrimSpace(rest)) == 0 {
			switch block.Type {
			case "RSA PRIVATE KEY":
				if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
					return &Credential{appID: parts[0], InstallationID: parts[1], key: key}, nil
				}
			case "PRIVATE KEY":
				if parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
					if key, ok := parsed.(*rsa.PrivateKey); ok {
						return &Credential{appID: parts[0], InstallationID: parts[1], key: key}, nil
					}
				}
			}
		}
	}
	return nil, errors.New("Expected a GitHub App RSA private key in PEM format")
}

func validID(id string) bool {
	n, err := strconv.ParseInt(id, 10, 64)
	return err == nil && n > 0 && strconv.FormatInt(n, 10) == id
}

func (c *Credential) JWT(now time.Time) (string, error) {
	claims, err := json.Marshal(struct {
		IssuedAt int64  `json:"iat"`
		Expires  int64  `json:"exp"`
		Issuer   string `json:"iss"`
	}{now.Add(-time.Minute).Unix(), now.Add(8 * time.Minute).Unix(), c.appID})
	if err != nil {
		return "", err
	}
	encode := base64.RawURLEncoding.EncodeToString
	payload := encode([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + encode(claims)
	hash := sha256.Sum256([]byte(payload))
	signature, err := rsa.SignPKCS1v15(rand.Reader, c.key, crypto.SHA256, hash[:])
	if err != nil {
		return "", err
	}
	return payload + "." + encode(signature), nil
}
