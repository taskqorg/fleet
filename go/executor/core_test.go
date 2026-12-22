package main

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func journal(t *testing.T) *sql.DB {
	db, err := openJournal(filepath.Join(t.TempDir(), "journal.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func count(db *sql.DB, table string) (n int) {
	db.QueryRow("SELECT count(*) FROM " + table).Scan(&n)
	return
}

// A host's existing journal must open under the new release, also when several processes open it at once, and keep its
// queued rows. A queued row's ID is never used again, so a late answer cannot remove or fail a newer receipt.
func journalUpgradeKeepsRows(t *testing.T) {
	sections, err := journalSections()
	noErr(t, err)
	path := filepath.Join(t.TempDir(), "journal.sqlite")
	old, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	noErr(t, err)
	for _, section := range sections[:11] {
		_, err := old.Exec(section)
		noErr(t, err)
	}
	_, err = old.Exec(`PRAGMA user_version=11;
		INSERT INTO outbox(rowid,route,body,attempts,last_error) VALUES(3,'/a','{"n":3}',2,'cut'),(7,'/b','{"n":7}',0,NULL)`)
	noErr(t, err)
	noErr(t, old.Close())
	errs := make(chan error, 4)
	for range cap(errs) {
		go func() {
			db, err := openJournal(path)
			if err == nil {
				err = db.Close()
			}
			errs <- err
		}()
	}
	for range cap(errs) {
		noErr(t, <-errs)
	}
	db, err := openJournal(path)
	noErr(t, err)
	defer db.Close()
	var rows string
	noErr(t, db.QueryRow(`SELECT group_concat(rowid||route||body||attempts||coalesce(last_error,'')||(enqueued_at>0),' ') FROM (SELECT rowid,* FROM outbox ORDER BY rowid)`).Scan(&rows))
	if want := `3/a{"n":3}2cut1 7/b{"n":7}01`; rows != want {
		t.Fatalf("queued rows %q, want %q", rows, want)
	}
	_, err = db.Exec("DELETE FROM outbox")
	noErr(t, err)
	var id, queued int64
	noErr(t, db.QueryRow("INSERT INTO outbox(route,body) VALUES('/c','{}') RETURNING rowid").Scan(&id))
	noErr(t, db.QueryRow("SELECT enqueued_at FROM outbox").Scan(&queued))
	if id != 8 || queued == 0 {
		t.Fatalf("new row: id %d, want 8 (never a used one), enqueued at %d", id, queued)
	}
}
