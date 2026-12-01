package tests

import . "github.com/pijalu/frigolite"

import (
	"strings"
	"testing"
)

// TestAnalyzeStat1IndexChoice pins the sqlite_stat1-driven index choice of
// analyze7: after `ANALYZE t1a`, `WHERE a=123 AND b=123` must search the
// ANALYZEd index t1a, not the unanalyzed t1b; and `ANALYZE t1cd` must make
// `WHERE c=123 AND d=123 AND b=123` search t1cd.
//
// The engine contract is SQLite's default index ladder (build.c
// sqlite3DefaultRowEst): an index with no sqlite_stat1 row is priced as
// "10 rows per key value over a table of at least 1000 rows", so a stat1 row
// whose rows-per-value is smaller (1 row for t1a's 256 unique a-values,
// 1 row for t1cd's unique (c,d) prefix) wins the comparison.
//
// Oracle (sqlite3 3.54, sqlite_stat1 verified identical to ours:
// t1|t1a|256 1 and t1|t1cd|256 86 1 for a 256-row t1):
//
//	EXPLAIN QUERY PLAN SELECT * FROM t1 WHERE a=123 AND b=123
//	  -> SEARCH t1 USING INDEX t1a (a=?)
//	EXPLAIN QUERY PLAN SELECT * FROM t1 WHERE c=123 AND b=123
//	  -> SEARCH t1 USING INDEX t1b (b=?)          [c alone is not selective]
//	EXPLAIN QUERY PLAN SELECT * FROM t1 WHERE a=123 AND c=123
//	  -> SEARCH t1 USING INDEX t1a (a=?)
//	EXPLAIN QUERY PLAN SELECT * FROM t1 WHERE c=123 AND d=123 AND b=123
//	  -> SEARCH t1 USING INDEX t1cd (c=? AND d=?)
func TestAnalyzeStat1IndexChoice(t *testing.T) {
	db, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if res := db.Exec(`
CREATE TABLE t1(a,b,c,d);
CREATE INDEX t1a ON t1(a);
CREATE INDEX t1b ON t1(b);
CREATE INDEX t1cd ON t1(c,d);
CREATE VIRTUAL TABLE nums USING wholenumber;
INSERT INTO t1 SELECT value, value, value/100, value FROM nums
              WHERE value BETWEEN 1 AND 256;
ANALYZE t1a;
ANALYZE t1cd;`); res.Error != nil {
		t.Fatalf("setup: %v", res.Error)
	}

	stat1 := db.Query("SELECT idx || '=' || stat FROM sqlite_stat1 ORDER BY rowid")
	if stat1.Error != nil {
		t.Fatalf("stat1: %v", stat1.Error)
	}
	if got, want := flattenRowsP2(stat1.Rows), "t1a=256 1 t1cd=256 86 1"; got != want {
		t.Fatalf("sqlite_stat1 = %q, want %q", got, want)
	}

	cases := []struct{ where, want string }{
		{"a=123 AND b=123", "SEARCH t1 USING INDEX t1a (a=?)"},
		{"c=123 AND b=123", "SEARCH t1 USING INDEX t1b (b=?)"},
		{"a=123 AND c=123", "SEARCH t1 USING INDEX t1a (a=?)"},
		{"c=123 AND d=123 AND b=123", "SEARCH t1 USING INDEX t1cd (c=? AND d=?)"},
	}
	for _, c := range cases {
		r := db.Query("EXPLAIN QUERY PLAN SELECT * FROM t1 WHERE " + c.where)
		if r.Error != nil {
			t.Fatalf("query plan for %q: %v", c.where, r.Error)
		}
		got := flattenRowsP2(r.Rows)
		if !strings.Contains(got, c.want) {
			t.Errorf("plan for %q = %q, want it to contain %q", c.where, got, c.want)
		}
	}
}
