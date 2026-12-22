package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5/pgtype"
)

func TestFleetPackRetentionInventory(t *testing.T) {
	dir := t.TempDir()
	const day = "2026-12-15"
	tree := day + "/garage/fleet"
	for _, path := range []string{tree + "/fleet/prod", "daily", "pre-deploy"} {
		if err := os.MkdirAll(filepath.Join(dir, path), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"daily/fleet-20261215.dump", tree + "/fleet/prod/in-backup"} {
		if err := os.WriteFile(filepath.Join(dir, path), []byte("invented backup"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	backups := readFleetPackBackups(root)
	withoutProof := backups
	withoutProof.confirmGarageRestores(nil)
	backups.confirmGarageRestores([][]byte{[]byte(`{"detail":"tree=2026-12-15/garage/fleet objects=1 bytes=15"}`)})
	before := pgtype.Timestamptz{Time: time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC), Valid: true}
	after := pgtype.Timestamptz{Time: before.Time.Add(48 * time.Hour), Valid: true}
	rows := map[string]db.FleetPackRetentionRootsRow{
		"retained": {Retained: true, DeletedAt: before}, "in-backup": {DeletedAt: before}, "newly-deleted": {DeletedAt: after}, "candidate": {DeletedAt: before},
	}
	if got := withoutProof.disposition(fleetPackPrefix+"candidate", rows["candidate"]); !strings.HasPrefix(got, "keep:") {
		t.Fatalf("missing restore proof selected deletion candidate: %q", got)
	}
	results := []string{"candidate", "in-backup", "newly-deleted", "retained", "unknown"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/fleet" || r.URL.Query().Get("prefix") != fleetPackPrefix ||
			r.URL.Query().Get("list-type") != "2" {
			t.Errorf("unexpected inventory request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		items, more, next := results[:2], "true", "<NextContinuationToken>opaque</NextContinuationToken>"
		if r.URL.Query().Get("continuation-token") == "opaque" {
			items, more, next = results[2:], "false", ""
		}
		fmt.Fprintf(w, "<ListBucketResult><IsTruncated>%s</IsTruncated>%s", more, next)
		for _, key := range items {
			fmt.Fprintf(w, "<Contents><Key>%s%s</Key><Size>12</Size></Contents>", fleetPackPrefix, key)
		}
		fmt.Fprint(w, "</ListBucketResult>")
	}))
	defer srv.Close()
	s3, err := newS3(srv.URL, "invented", "invented", nil)
	if err != nil {
		t.Fatal(err)
	}
	var report fleetPackInventory
	err = s3.listInventory(t.Context(), "fleet", fleetPackPrefix, func(o s3InventoryObject) {
		report.observe(o, rows, backups)
	})
	if err != nil {
		t.Fatal(err)
	}
	var candidates []string
	for _, row := range report.Packs {
		if strings.HasPrefix(row.Reason, "candidate:") {
			candidates = append(candidates, row.Key)
		}
	}
	if !slices.Equal(candidates, []string{fleetPackPrefix + "candidate"}) ||
		report.CandidateBytes != 12 || report.ListedCount != 5 || report.ListedBytes != 60 || report.UnidentifiedCount != 1 {
		t.Fatalf("wrong preview: %+v", report)
	}
}
