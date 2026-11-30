package frigolite_test

import (
	"testing"

	"github.com/pijalu/frigolite"
)

// TestNativeWithoutRowidUpdateReplaceSelfExclusion pins UPDATE REPLACE on a
// WITHOUT ROWID table: conflict resolution must delete the conflicting row,
// never the row being updated. Oracle: sqlite3 3.54.0.
func TestNativeWithoutRowidUpdateReplaceSelfExclusion(t *testing.T) {
	db, err := frigolite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	for _, sql := range []string{
		"CREATE TABLE t2(a INTEGER PRIMARY KEY ON CONFLICT IGNORE, b INTEGER UNIQUE ON CONFLICT FAIL, c INTEGER UNIQUE ON CONFLICT REPLACE, d INTEGER UNIQUE ON CONFLICT ABORT, e INTEGER UNIQUE ON CONFLICT ROLLBACK) WITHOUT ROWID",
		"INSERT INTO t2 VALUES(1,1,1,1,1)",
		"INSERT INTO t2 VALUES(2,2,2,2,2)",
		"INSERT INTO t2 VALUES(3,3,1,3,3)",
		"UPDATE t2 SET c=c-1 WHERE c=2",
	} {
		if res := db.Exec(sql); res.Error != nil {
			t.Fatalf("%s: %v", sql, res.Error)
		}
	}
	res := db.Query("SELECT * FROM t2")
	if res.Error != nil {
		t.Fatal(res.Error)
	}
	if got, want := flattenUpsertIdentityRows(res.Rows), "2 2 1 2 2"; got != want {
		t.Fatalf("rows got [%s], want [%s]", got, want)
	}
	res = db.Query("PRAGMA integrity_check")
	if res.Error != nil {
		t.Fatal(res.Error)
	}
	if got := flattenUpsertIdentityRows(res.Rows); got != "ok" {
		t.Fatalf("integrity_check got [%s], want ok", got)
	}
}
