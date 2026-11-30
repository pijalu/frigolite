package frigolite_test

import (
	"testing"

	"github.com/pijalu/frigolite"
)

// TestNativeWithoutRowidDuplicatePKIndexDelete pins S33 index payloads when a
// WITHOUT ROWID index key already contains the whole PRIMARY KEY: the entry
// has no rowid/PK tail, so DELETE must remove exactly that entry. Oracle:
// sqlite3 3.54.0.
func TestNativeWithoutRowidDuplicatePKIndexDelete(t *testing.T) {
	db, err := frigolite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	for _, sql := range []string{
		"CREATE TABLE t1(a INT PRIMARY KEY, b INT, c INT, d INT, e INT) WITHOUT ROWID",
		"CREATE UNIQUE INDEX t1a ON t1(a)",
		"INSERT INTO t1(a,b,c,d,e) VALUES(1,2,3,4,5)",
		"DELETE FROM t1",
	} {
		if res := db.Exec(sql); res.Error != nil {
			t.Fatalf("%s: %v", sql, res.Error)
		}
	}
	res := db.Query("PRAGMA integrity_check")
	if res.Error != nil {
		t.Fatal(res.Error)
	}
	if got := flattenUpsertIdentityRows(res.Rows); got != "ok" {
		t.Fatalf("integrity_check got [%s], want ok", got)
	}
}

// TestNativeWithoutRowidDuplicatePKIndexReplace pins the same S33 payload shape
// on REPLACE conflict resolution: CREATE INDEX backfill and REPLACE deletion
// must both use the keyless-tail index record.
func TestNativeWithoutRowidDuplicatePKIndexReplace(t *testing.T) {
	db, err := frigolite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	for _, sql := range []string{
		"CREATE TABLE t1(x TEXT PRIMARY KEY NOT NULL, y TEXT NOT NULL, z INTEGER) WITHOUT ROWID",
		"INSERT INTO t1 VALUES('alpha', 'beta', 1)",
		"CREATE UNIQUE INDEX t1xy ON t1(x, y)",
		"REPLACE INTO t1(x, y, z) VALUES('alpha', 'gamma', 1)",
	} {
		if res := db.Exec(sql); res.Error != nil {
			t.Fatalf("%s: %v", sql, res.Error)
		}
	}
	res := db.Query("PRAGMA integrity_check")
	if res.Error != nil {
		t.Fatal(res.Error)
	}
	if got := flattenUpsertIdentityRows(res.Rows); got != "ok" {
		t.Fatalf("integrity_check got [%s], want ok", got)
	}
}
