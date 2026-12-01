package tests

import . "github.com/pijalu/frigolite"

import (
	"strings"
	"testing"
)

// TestExplainDrivingLoopSkipsJoinBoundRefs pins the where.c constraint
// prerequisite rule behind tpch01-1.1: a loop's index choice may only use
// constraints whose bound is available when the loop starts. The driving table
// of the tpch Q1 join has both `p_partkey = l_partkey` (a join equality, no
// value yet) and `p_type = 'LARGE PLATED STEEL'` (a constant), and the plan
// must SEARCH part through the index on p_type rather than through the primary
// key index on the join column.
//
// Oracle (sqlite3 3.54) with the tpch01 fixture's sqlite_stat1 rows
// (part|bootleg_pti|20000 134, lineitem|lpki2|600572 31, ...) plans:
//
//	SEARCH part USING INDEX bootleg_pti (p_type=?)
//	SEARCH lineitem USING INDEX lpki2 (l_partkey=?)
//	...
func TestExplainDrivingLoopSkipsJoinBoundRefs(t *testing.T) {
	db, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if res := db.Exec(`
CREATE TABLE part (p_partkey INTEGER NOT NULL, p_type VARCHAR(25) NOT NULL);
CREATE TABLE lineitem (l_partkey INTEGER NOT NULL, l_orderkey INTEGER NOT NULL);
CREATE INDEX ppki ON part(p_partkey);
CREATE INDEX bootleg_pti ON part(p_type);
CREATE INDEX lpki2 ON lineitem(l_partkey);
ANALYZE sqlite_master;
INSERT INTO sqlite_stat1 VALUES('part','bootleg_pti','20000 134');
INSERT INTO sqlite_stat1 VALUES('part','ppki','20000 1');
INSERT INTO sqlite_stat1 VALUES('lineitem','lpki2','600572 31');`); res.Error != nil {
		t.Fatalf("setup: %v", res.Error)
	}

	r := db.Query(`EXPLAIN QUERY PLAN
SELECT * FROM part, lineitem
 WHERE p_partkey = l_partkey AND p_type = 'LARGE PLATED STEEL'`)
	if r.Error != nil {
		t.Fatalf("query plan: %v", r.Error)
	}
	got := flattenRowsP2(r.Rows)
	if !strings.Contains(got, "SEARCH part USING INDEX bootleg_pti (p_type=?)") {
		t.Errorf("plan = %q, want the driving loop to SEARCH part USING INDEX bootleg_pti (p_type=?)", got)
	}
	if !strings.Contains(got, "SEARCH lineitem USING INDEX lpki2 (l_partkey=?)") {
		t.Errorf("plan = %q, want the inner loop to SEARCH lineitem USING INDEX lpki2 (l_partkey=?)", got)
	}
}
