package main

import (
	"os"
	"path/filepath"
	"testing"
)

// Requirement: independently published UI matches its qualified backend.
// Risk: a signed but incompatible or incomplete UI replaces the working app.
func uiNeedsItsBackend(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"index.html", "screens.json", "sw.js"} {
		os.WriteFile(filepath.Join(dir, name), []byte("fixture"), 0600)
	}
	os.WriteFile(filepath.Join(dir, "release.json"), []byte(`{"kind":"ui","version":"1.261112.1","backendVersion":"1.261112.0","commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`), 0600)
	if err := validateUI(dir, "1.261112.1", "1.261112.0"); err != nil {
		t.Fatal(err)
	}
	if err := validateUI(dir, "1.261112.1", "1.261112.2"); err == nil {
		t.Fatal("accepted another backend")
	}
	if err := validateUI(dir, "1.261112.2", "1.261112.0"); err == nil {
		t.Fatal("accepted another UI version")
	}
	os.Remove(filepath.Join(dir, "index.html"))
	if err := validateUI(dir, "1.261112.1", "1.261112.0"); err == nil {
		t.Fatal("accepted incomplete app")
	}
}

// Requirement: UI staging cannot reuse a native archive or bypass compatibility.
// Risk: same-version cache entries skip signature/manifest admission.
func stagedUIIsCheckedAgain(t *testing.T) {
	f := newFixture(t)
	f.p.stage = t.TempDir()
	f.p.uiBackend = "1.261112.0"
	ver := "1.261112.1"
	native := filepath.Join(f.p.stage, ver+".tmp")
	os.MkdirAll(native, 0700)
	os.WriteFile(filepath.Join(native, "release.json"), []byte(`{"version":"`+ver+`"}`), 0600)
	if _, err := f.u.fetch(f.p, ver); err == nil {
		t.Fatal("reused native staging")
	}
	ui := filepath.Join(f.p.stage, "ui-"+ver+".tmp")
	os.MkdirAll(ui, 0700)
	for _, name := range []string{"index.html", "screens.json", "sw.js"} {
		os.WriteFile(filepath.Join(ui, name), []byte("fixture"), 0600)
	}
	os.WriteFile(filepath.Join(ui, "release.json"), []byte(`{"kind":"ui","version":"`+ver+`","backendVersion":"1.261112.9","commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`), 0600)
	if _, err := f.u.fetch(f.p, ver); err == nil {
		t.Fatal("reused incompatible UI staging")
	}
}
