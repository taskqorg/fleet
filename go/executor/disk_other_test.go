package main

import (
	"testing"

	"fleet/contract"
)

func TestOtherDiskBytes(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	d := contract.HostDisk{Free: f(300e9), Total: f(1000e9), SessionsWorktree: f(100e9), SessionsOther: f(50e9), Spool: f(1e9)}
	if got := otherDiskBytes(d); got == nil || *got != 549e9 {
		t.Fatalf("other = %v, want 549e9", got)
	}
	d.Free = nil
	if otherDiskBytes(d) != nil {
		t.Fatal("unreadable volume must leave other unknown")
	}
}
