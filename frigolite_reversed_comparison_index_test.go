package frigolite_test

import (
	"testing"

	"github.com/pijalu/frigolite"
)

// TestNativeReversedComparisonIndexOrder pins an indexed range predicate with
// the constant on the left. sqlite3 flips the comparison and drives the index
// in key order, so rows arrive as 5,4 rather than rowid order 4,5.
// Oracle: sqlite3 3.54.0.
func TestNativeReversedComparisonIndexOrder(t *testing.T) {
	db, err := frigolite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	for _, sqlText := range []string{
		"CREATE TABLE t1(a INTEGER PRIMARY KEY, b, c)",
		"INSERT INTO t1 VALUES(4,'one','two')",
		"INSERT INTO t1 VALUES(5,'hello','world')",
		"INSERT INTO t1 VALUES(6,'second','entry')",
		"INSERT INTO t1 VALUES(8,'y','z')",
		"CREATE INDEX i1 ON t1(b)",
	} {
		if res := db.Exec(sqlText); res.Error != nil {
			t.Fatalf("%s: %v", sqlText, res.Error)
		}
	}
	res := db.Query("SELECT rowid, * FROM t1 WHERE 'second'>b")
	if res.Error != nil {
		t.Fatal(res.Error)
	}
	if got, want := flattenUpsertIdentityRows(res.Rows), "5 5 hello world | 4 4 one two"; got != want {
		t.Fatalf("rows got [%s], want [%s]", got, want)
	}
}
