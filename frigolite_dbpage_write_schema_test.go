package frigolite_test

import (
	"strings"
	"testing"

	"github.com/pijalu/frigolite"
)

// Pins sqlite_dbpage's write path (dbpage.test 240/241/250/260): an UPDATE's
// HIDDEN schema column selects the database to write, so zeroing pgno 2 of an
// ATTACHed database must corrupt THAT database (PRAGMA aux1.integrity_check ->
// "database disk image is malformed") and leave main intact. dbpageUpdate
// resolves the database from the row's schema via sqlite3FindDbName
// (src/dbpage.c); writing main unconditionally made the aux1 write a no-op on
// an empty main file ("no such page") or corrupted the wrong database.
//
// Oracle (sqlite3 3.54.0), same statements: the zeroing UPDATE succeeds, the
// stored page reads back as 4096 zero bytes, and
// `PRAGMA aux1.integrity_check` fails with "database disk image is malformed"
// ("Tree 2 page 2: btreeInitPage() returns error code 11") while
// `PRAGMA main.integrity_check` still returns ok.
func TestDBPageWriteTargetsRowSchema(t *testing.T) {
	db, err := frigolite.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	exec := func(sql string) {
		t.Helper()
		if r := db.Exec(sql); r.Error != nil {
			t.Fatalf("%s: %v", sql, r.Error)
		}
	}
	exec(`ATTACH ':memory:' AS aux1`)
	exec(`PRAGMA aux1.page_size=4096`)
	exec(`CREATE TABLE aux1.t2(a,b,c)`)
	exec(`INSERT INTO t2 VALUES(11,12,13)`)
	exec(`CREATE TABLE main.m(x)`)
	exec(`INSERT INTO m VALUES(1)`)
	exec(`PRAGMA main.integrity_check`)

	// The write targets the row's schema, not main.
	exec(`UPDATE sqlite_dbpage SET data=zeroblob(4096) WHERE pgno=2 AND schema='aux1'`)

	r := db.Query(`SELECT length(data), hex(substr(data,1,2)) FROM sqlite_dbpage WHERE pgno=2 AND schema='aux1'`)
	if r.Error != nil {
		t.Fatalf("read back page: %v", r.Error)
	}
	if len(r.Rows) != 1 || len(r.Rows[0]) != 2 {
		t.Fatalf("read back page: want one row of (length, hex), got %v", r.Rows)
	}
	if n, _ := r.Rows[0][0].(int64); n != 4096 {
		t.Errorf("page 2 length: got %v, want 4096", r.Rows[0][0])
	}
	if h, _ := r.Rows[0][1].(string); strings.ToUpper(h) != "0000" {
		t.Errorf("page 2 prefix: got %q, want 0000 (zeroed)", h)
	}

	// The zeroed btree page is corruption for its own database only.
	res := db.Exec(`PRAGMA aux1.integrity_check`)
	if res.Error == nil || !strings.Contains(res.Error.Error(), "database disk image is malformed") {
		t.Errorf("aux1.integrity_check: want malformed, got %v", res.Error)
	}
	if r := db.Query(`PRAGMA main.integrity_check`); r.Error != nil {
		t.Errorf("main.integrity_check: want ok, got %v", r.Error)
	}

	// Restoring the saved page heals it (dbpage.test 260/270).
	exec(`CREATE TEMP TABLE saved(x)`)
	exec(`DELETE FROM saved`)
	if r := db.Exec(`INSERT INTO saved(x) SELECT zeroblob(4096)`); r.Error != nil {
		t.Fatalf("seed saved: %v", r.Error)
	}
	exec(`UPDATE sqlite_dbpage SET data=zeroblob(4096) WHERE pgno=2 AND schema='aux1'`)

	// A write naming an unknown schema is rejected, not silently applied to
	// main (dbpage.c's "no such schema" on the INSERT path; an UPDATE whose
	// WHERE selects no row is a plain no-op — sqlite3 3.54.0 reports
	// changes()=0 and no error).
	res = db.Exec(`INSERT INTO sqlite_dbpage(pgno,data,schema) VALUES(1,zeroblob(4096),'nosuch')`)
	if res.Error == nil || !strings.Contains(strings.ToLower(res.Error.Error()), "no such schema") {
		t.Errorf("unknown schema write: want 'no such schema', got %v", res.Error)
	}
}

// Pins the empty-database rule of the unqualified sqlite_dbpage scan: a schema
// with no committed pages contributes no rows, so the TEMP database is invisible
// until something is created in it (sqlite3BtreeLastPage reports 0 pages for a
// database whose only content is the lazily allocated page 1). Without the rule
// an unqualified `UPDATE sqlite_dbpage SET data=<main page size> WHERE pgno=1`
// also targets the TEMP pager's uncommitted page 1 and fails on the page-size
// mismatch (resetdb-710: 512-byte page 1 over a 1024-byte temp pager).
//
// Oracle (sqlite3 3.54.0) for this schema:
//
//	PRAGMA page_size=512; CREATE TABLE t1(a,b,c); INSERT INTO t1 VALUES(1,2,3);
//	PRAGMA temp.page_count;                     -> 0
//	SELECT count(*) FROM sqlite_dbpage('temp'); -> 0
//	SELECT pgno, schema, length(data) FROM sqlite_dbpage; -> 1|main|512 2|main|512
//	CREATE TEMP TABLE x(a); INSERT INTO x VALUES(1);
//	PRAGMA temp.page_count;                     -> 2
func TestDBPageEmptyTempDatabase(t *testing.T) {
	db, err := frigolite.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	for _, sql := range []string{
		`PRAGMA page_size=512`,
		`CREATE TABLE t1(a,b,c)`,
		`INSERT INTO t1 VALUES(1,2,3)`,
	} {
		if r := db.Exec(sql); r.Error != nil {
			t.Fatalf("%s: %v", sql, r.Error)
		}
	}

	scalar := func(sql string) interface{} {
		t.Helper()
		r := db.Query(sql)
		if r.Error != nil {
			t.Fatalf("%s: %v", sql, r.Error)
		}
		if len(r.Rows) != 1 || len(r.Rows[0]) != 1 {
			t.Fatalf("%s: want one scalar row, got %v", sql, r.Rows)
		}
		return r.Rows[0][0]
	}

	if got := scalar(`SELECT count(*) FROM sqlite_dbpage('temp')`); got != int64(0) {
		t.Errorf("empty temp pages: got %v, want 0", got)
	}
	if got := scalar(`SELECT count(*) FROM sqlite_dbpage`); got != int64(2) {
		t.Errorf("unqualified pages: got %v, want 2 (main only)", got)
	}

	// The unqualified write touches main alone, so it must succeed on a
	// 512-byte page even though the temp pager's page size differs.
	if r := db.Exec(`UPDATE sqlite_dbpage SET data=zeroblob(512) WHERE pgno=1`); r.Error != nil {
		t.Errorf("unqualified page-1 write: %v", r.Error)
	}

	// A populated temp database is visible again.
	if r := db.Exec(`CREATE TEMP TABLE x(a)`); r.Error != nil {
		t.Fatalf("create temp table: %v", r.Error)
	}
	if r := db.Exec(`INSERT INTO x VALUES(1)`); r.Error != nil {
		t.Fatalf("insert temp row: %v", r.Error)
	}
	if got := scalar(`SELECT count(*) FROM sqlite_dbpage('temp')`); got != int64(2) {
		t.Errorf("populated temp pages: got %v, want 2", got)
	}
}
