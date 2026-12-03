package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"fleet/contract"
)

type inventoryDiagnostic struct {
	host       string
	secret     []byte
	incomplete bool
	sample     contract.InventoryDiagnostic
}

type pendingInventoryDiagnostic struct {
	at   int64
	body json.RawMessage
}

func (e *executor) newInventoryDiagnostic() *inventoryDiagnostic {
	if platform() != string(contract.PlatformWin32) || e.url == "" {
		return nil
	}
	key, err := inventorySecret(e.root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "executor: inventory diagnostic key unavailable")
		return nil
	}
	return &inventoryDiagnostic{host: e.host, secret: key, sample: contract.InventoryDiagnostic{
		Directories: []contract.InventoryDirectory{},
		Sweep:       []contract.InventorySweepReceipt{},
		Reconciled:  []contract.InventoryReconcileReceipt{},
	}}
}

const inventoryKeyFile = "inventory-diagnostic.key"

// Publish the private key only after writing it. Concurrent scan and cleanup
// callers must use the same key even when they first observe the workspace.
func inventorySecret(root string) ([]byte, error) {
	path := filepath.Join(root, inventoryKeyFile)
	stored, err := hostSecret(path)
	if err == nil {
		key, err := hex.DecodeString(stored)
		if err != nil || len(key) != sha256.Size {
			return nil, errors.New("invalid inventory diagnostic key")
		}
		return key, nil
	}
	if !os.IsNotExist(err) {
		return nil, err
	}
	key := make([]byte, sha256.Size)
	rand.Read(key)
	f, err := os.CreateTemp(root, ".inventory-key-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(hex.EncodeToString(key))
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return nil, err
	}
	if err := os.Link(f.Name(), path); err != nil {
		if os.IsExist(err) {
			return inventorySecret(root)
		}
		return nil, err
	}
	return key, nil
}

func (d *inventoryDiagnostic) key(path string) string {
	return inventoryPathKey(d.secret, d.host, path)
}

func inventoryPathKey(secret []byte, namespace, path string) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(namespace + "\x00" + filepath.Clean(path)))
	return hex.EncodeToString(mac.Sum(nil))
}

func (d *inventoryDiagnostic) measured(path string, legacy bool, size int64, worktree, complete bool) {
	if d == nil {
		return
	}
	d.incomplete = d.incomplete || !complete
	root := contract.InventoryRootEffective
	if legacy {
		root = contract.InventoryRootLegacy
	}
	d.sample.Directories = append(d.sample.Directories, contract.InventoryDirectory{
		Key: d.key(path), Root: root, Bytes: size, Worktree: worktree,
	})
}

func (d *inventoryDiagnostic) swept(path string, outcome contract.InventorySweepOutcome) {
	if d != nil {
		d.sample.Sweep = append(d.sample.Sweep, contract.InventorySweepReceipt{Key: d.key(path), Outcome: outcome})
	}
}

func (d *inventoryDiagnostic) reconciled(path string, layout contract.InventoryLayout, outcome contract.InventoryOutcome) {
	if d != nil {
		d.sample.Reconciled = append(d.sample.Reconciled, contract.InventoryReconcileReceipt{
			Key: d.key(path), Layout: layout, Outcome: outcome,
		})
	}
}

func (e *executor) retainInventoryDiagnostic(d *inventoryDiagnostic, at int64) {
	if d == nil {
		return
	}
	if d.incomplete {
		fmt.Fprintln(os.Stderr, "executor: inventory diagnostic census incomplete")
		return
	}
	d.sample.InventoryAt = at
	raw := enc(d.sample)
	if len(raw) > maxRequestBytes {
		fmt.Fprintln(os.Stderr, "executor: inventory diagnostic exceeds host request size")
		return
	}
	e.inventorySend.Store(&pendingInventoryDiagnostic{at: at, body: json.RawMessage(raw)})
}
