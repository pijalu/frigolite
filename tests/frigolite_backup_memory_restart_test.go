package tests

import . "github.com/pijalu/frigolite"

import (
	"fmt"
	"testing"
)

// TestBackupMemorySourceRestartsAfterWrite pins backup-10.2.5: a write to an
// in-memory source after a partial backup restarts the copy, so the next
// bounded step is still SQLITE_OK rather than SQLITE_DONE.
func TestBackupMemorySourceRestartsAfterWrite(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	src, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()

	if r := src.Exec("PRAGMA page_size=1024; CREATE TABLE t1(a INTEGER PRIMARY KEY, b BLOB); INSERT INTO t1 VALUES(1, randomblob(200));"); r.Error != nil {
		t.Fatal(r.Error)
	}
	for range 8 {
		if r := src.Exec("INSERT INTO t1 SELECT NULL, randomblob(200) FROM t1"); r.Error != nil {
			t.Fatal(r.Error)
		}
	}

	pages := queryBackupInt(t, src, "PRAGMA page_count")
	if pages <= 50 || pages >= 75 {
		t.Fatalf("source page_count=%d, want 50 < n < 75", pages)
	}

	dst, err := Open("bak.db")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()

	b, err := src.NewBackup(dst, "main", "main")
	if err != nil {
		t.Fatal(err)
	}
	if rc := b.Step(50); rc != "SQLITE_OK" {
		t.Fatalf("first Step(50)=%s, want SQLITE_OK", rc)
	}

	if r := src.Exec("UPDATE t1 SET b = randomblob(200) WHERE a IN (1, 250)"); r.Error != nil {
		t.Fatal(r.Error)
	}
	if rc := b.Step(50); rc != "SQLITE_OK" {
		t.Fatalf("Step(50) after source write=%s, want SQLITE_OK", rc)
	}
	if rc := b.Finish(); rc != "SQLITE_OK" {
		t.Fatalf("Finish=%s, want SQLITE_OK", rc)
	}

	r := dst.Query("PRAGMA integrity_check")
	if r.Error != nil {
		t.Fatal(r.Error)
	}
	if len(r.Rows) != 1 || fmt.Sprint(r.Rows[0][0]) != "ok" {
		t.Fatalf("integrity_check=%v, want ok", r.Rows)
	}
}

func queryBackupInt(t *testing.T, db *DB, sql string) int {
	t.Helper()
	r := db.Query(sql)
	if r.Error != nil {
		t.Fatal(r.Error)
	}
	if len(r.Rows) != 1 || len(r.Rows[0]) != 1 {
		t.Fatalf("%s returned %v, want one integer", sql, r.Rows)
	}
	switch v := r.Rows[0][0].(type) {
	case int64:
		return int(v)
	case int:
		return v
	default:
		t.Fatalf("%s returned %T, want integer", sql, r.Rows[0][0])
		return 0
	}
}
