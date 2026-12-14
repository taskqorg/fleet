package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStageContextFileRecoveryAndCollision(t *testing.T) {
	dir := t.TempDir()
	rel := "context-sources/specq/abc/engineering/a.md"
	data := []byte("pinned\n")
	if err := stageContextFile(dir, rel, data); err != nil {
		t.Fatal(err)
	}
	// same-session recovery re-stages identical bytes
	if err := stageContextFile(dir, rel, data); err != nil {
		t.Fatalf("recovery: %v", err)
	}
	ents, _ := os.ReadDir(filepath.Dir(filepath.Join(dir, rel)))
	if len(ents) != 1 {
		t.Fatalf("temp files left: %v", ents)
	}
	// genuine collision is refused and the file is preserved
	if err := stageContextFile(dir, rel, []byte("other")); err == nil || err.Error() != "instruction-source-input-conflict" {
		t.Fatalf("collision: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, rel)); string(b) != string(data) {
		t.Fatal("mismatched input overwritten")
	}
	// non-regular input is refused
	rel2 := "context-sources/specq/abc/b.md"
	if err := os.MkdirAll(filepath.Join(dir, rel2), 0700); err != nil {
		t.Fatal(err)
	}
	if err := stageContextFile(dir, rel2, data); err == nil || err.Error() != "instruction-source-input-conflict" {
		t.Fatalf("dir collision: %v", err)
	}
}
