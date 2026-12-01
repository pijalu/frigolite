package tests

import . "github.com/pijalu/frigolite"

import (
	"strings"
	"testing"
)

// TestExplainTransitiveJoinConstraint pins rowvalue-34.5: a range on the inner
// table's USING column reaches the outer table's index through the join
// equality, because substituting `t1.id = t2.id` into `t2.id > 999` yields a
// bound that needs no other loop (where.c's transitive constraint: the
// WHERE_EQUIV equivalence class of the column is scanned together with the
// column's own terms).
//
// Oracle (sqlite3 3.54) on the same statements:
//
//	QUERY PLAN
//	|--SEARCH t1 USING COVERING INDEX t1a (a=? AND id>?)
//	`--SEARCH t2 USING INTEGER PRIMARY KEY (rowid=?)
func TestExplainTransitiveJoinConstraint(t *testing.T) {
	db, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if res := db.Exec(`
CREATE TABLE t1(id INTEGER PRIMARY KEY, a INT);
CREATE INDEX t1a ON t1(a,id);
CREATE TABLE t2(id INTEGER PRIMARY KEY);
INSERT INTO t1 VALUES(1,777),(2,777);
INSERT INTO t2 VALUES(1)`); res.Error != nil {
		t.Fatalf("setup: %v", res.Error)
	}

	// The USING(id) join must also produce the inner rowid SEARCH.
	plan := func(sql string) string {
		t.Helper()
		r := db.Query("EXPLAIN QUERY PLAN " + sql)
		if r.Error != nil {
			t.Fatalf("query plan for %q: %v", sql, r.Error)
		}
		return flattenRowsP2(r.Rows)
	}
	got := plan(`SELECT * FROM t1 JOIN t2 USING(id) WHERE t1.a=777 AND t2.id>999 ORDER BY t1.id`)
	if !strings.Contains(got, "SEARCH t1 USING COVERING INDEX t1a (a=? AND id>?)") {
		t.Errorf("plan = %q, want the t1 loop to report (a=? AND id>?)", got)
	}
	if !strings.Contains(got, "SEARCH t2 USING INTEGER PRIMARY KEY (rowid=?)") {
		t.Errorf("plan = %q, want the USING(id) join to SEARCH t2 by rowid", got)
	}

	// The same derivation must work for an explicit ON equality, and the
	// results must stay correct (the derived bound is implied by the WHERE).
	got = plan(`SELECT * FROM t1 JOIN t2 ON t1.id=t2.id WHERE t1.a=777 AND t2.id>999`)
	if !strings.Contains(got, "SEARCH t1 USING COVERING INDEX t1a (a=? AND id>?)") {
		t.Errorf("plan = %q (ON form), want the t1 loop to report (a=? AND id>?)", got)
	}
	if res := db.Query(`SELECT count(*) FROM t1 JOIN t2 USING(id) WHERE t1.a=777 AND t2.id>999`); res.Error != nil ||
		flattenRowsP2(res.Rows) != "0" {
		t.Fatalf("result = %v (err %v), want 0 rows counted", res.Rows, res.Error)
	}
}
