package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func scriptExecutor(t *testing.T) (*executor, string) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	db := journal(t)
	os.MkdirAll(filepath.Join(root, "spool"), 0o755)
	return &executor{db: db, ex: db, root: root, host: "fake", live: map[string]*live{}, sessions: filepath.Join(root, "sessions"), harnessCache: map[string]M{}}, root
}

func lastReceipt(e *executor, cid string) string {
	rs, _ := e.db.Query("SELECT body FROM outbox WHERE route='/api/hosts/receipts'")
	defer rs.Close()
	last := ""
	for rs.Next() {
		var b string
		rs.Scan(&b)
		if v := decM(b); jStr(v, "commandId") == cid {
			last = jStr(v, "status")
		}
	}
	return last
}

func settle(t *testing.T, e *executor, execution string) {
	for i := 0; i < 400; i++ {
		if err := e.tick(); err != nil {
			t.Fatal(err)
		}
		if _, ok := e.live[execution]; !ok {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("script did not settle")
}
