package githubapp

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// SealedPrefix distinguishes encrypted App credentials during file-only restore.
const SealedPrefix = "fleet-github-app-v1:"

func Seal(secretDir, fingerprint, value string) (string, error) {
	keyPath := filepath.Join(secretDir, ".github-app-wrapping-key")
	aead, err := readCipher(keyPath)
	if errors.Is(err, os.ErrNotExist) {
		if err := createWrappingKey(keyPath); err != nil {
			return "", err
		}
		aead, err = readCipher(keyPath)
	}
	if err != nil {
		return "", err
	}
	sealed := aead.Seal(nil, nil, []byte(value), []byte(fingerprint))
	return SealedPrefix + base64.StdEncoding.EncodeToString(sealed), nil
}

func Open(secretDir, fingerprint, envelope string) (string, error) {
	encoded, ok := strings.CutPrefix(envelope, SealedPrefix)
	if !ok {
		return "", errors.New("invalid GitHub App credential envelope")
	}
	sealed, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", errors.New("invalid GitHub App credential envelope")
	}
	aead, err := readCipher(filepath.Join(secretDir, ".github-app-wrapping-key"))
	if err != nil {
		return "", err
	}
	value, err := aead.Open(nil, nil, sealed, []byte(fingerprint))
	return string(value), err
}

func readCipher(path string) (cipher.AEAD, error) {
	key, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(key) != 32 {
		return nil, errors.New("invalid GitHub App wrapping key")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

// Publish a complete wrapping key once, even if two adds race. Only Seal creates it.
func createWrappingKey(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".github-app-wrapping-key-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	key := make([]byte, 32)
	rand.Read(key)
	if _, err := f.Write(key); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := os.Link(f.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
