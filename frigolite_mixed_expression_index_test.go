package frigolite_test

import (
	"testing"

	"github.com/pijalu/frigolite"
)

// TestNativeMixedExpressionIndexBackfill pins CREATE INDEX whose key list
// mixes plain columns and expressions. All key terms must be backfilled and
// maintained, otherwise index scans and integrity_check miss rows.
// Oracle: sqlite3 3.54.0.
func TestNativeMixedExpressionIndexBackfill(t *testing.T) {
	db, err := frigolite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	for _, sqlText := range []string{
		"CREATE TABLE t1(a,b,c)",
		"INSERT INTO t1(a,b,c) VALUES('In_the_beginning_was_the_Word',1,1),('and_the_Word_was_with_God',1,2),('and_the_Word_was_God',1,3),('The_same_was_in_the_beginning_with_God',2,1),('All_things_were_made_by_him',3,1),('and_without_him_was_not_any_thing_made_that_was_made',3,2)",
		"CREATE INDEX t1ba ON t1(b,substr(a,2,3),c)",
	} {
		if res := db.Exec(sqlText); res.Error != nil {
			t.Fatalf("%s: %v", sqlText, res.Error)
		}
	}
	res := db.Query("SELECT c FROM t1 WHERE b=1 AND substr(a,2,3)='nd_' ORDER BY c")
	if res.Error != nil {
		t.Fatal(res.Error)
	}
	if got, want := flattenUpsertIdentityRows(res.Rows), "2 | 3"; got != want {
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

// TestNativeExpressionIndexIntegerAffinityProbe pins an expression-index
// lookup where the indexed column has INTEGER affinity. sqlite3 applies the
// column affinity to inserted strings but the expression index stores
// lower(a) as text; the probe must match those text keys.
// Oracle: sqlite3 3.54.0.
func TestNativeExpressionIndexIntegerAffinityProbe(t *testing.T) {
	db, err := frigolite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	for _, sqlText := range []string{
		"CREATE TABLE t1 (a INTEGER, b)",
		"CREATE INDEX idx1 ON t1 (lower(a))",
		"INSERT INTO t1 VALUES('0001234',3)",
		"INSERT INTO t1 VALUES('1234',0),('001234',2),('01234',1)",
	} {
		if res := db.Exec(sqlText); res.Error != nil {
			t.Fatalf("%s: %v", sqlText, res.Error)
		}
	}
	res := db.Query("SELECT b FROM t1 WHERE lower(a)='1234' ORDER BY +b")
	if res.Error != nil {
		t.Fatal(res.Error)
	}
	if got, want := flattenUpsertIdentityRows(res.Rows), "0 | 1 | 2 | 3"; got != want {
		t.Fatalf("rows got [%s], want [%s]", got, want)
	}
}
