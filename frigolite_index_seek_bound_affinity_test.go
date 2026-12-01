package frigolite_test

import (
	"testing"

	"github.com/pijalu/frigolite"
)

// Pins for the index-seek bound affinity rule (affinity2-600/601 and the
// sibling shapes it implies): wherecode.c's codeAllEqualityTerms and
// updateRangeAffinityStr clear the key's affinity entry whenever
// sqlite3ExprNeedsNoAffinityChange(pRight, zAff) says the conversion cannot
// change the constant's storage class — an INTEGER or FLOAT constant against a
// numeric-or-higher affinity column keeps its own class. Without that skip the
// probe is rounded to the column's REAL affinity (3175546974276630385 →
// 3.1755469742766305e+18), the seek key collapses onto the stored row, and the
// range scan finds nothing.
//
// Every expected value below was produced by the sqlite3 3.54.0 CLI against
// the same schema:
//
//	CREATE TABLE t0(c0 REAL UNIQUE);
//	INSERT INTO t0(c0) VALUES (3175546974276630385),(1.5),(-2.0);
//	SELECT count(*) FROM t0 WHERE 3175546974276630385 < c0;   -> 1
//	SELECT count(*) FROM t0 WHERE c0 BETWEEN 1 AND 3175546974276630385; -> 1
//
// and the affinities of the probe's own operands still govern (a TEXT column
// converts the numeric literal, an untyped column clears the affinity, a REAL
// one keeps it).
func TestIndexSeekBoundAffinity(t *testing.T) {
	db, err := frigolite.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	setup := []string{
		`CREATE TABLE t0(c0 REAL UNIQUE)`,
		`INSERT INTO t0(c0) VALUES (3175546974276630385),(1.5),(-2.0)`,
		`CREATE TABLE k(kk)`,
		`INSERT INTO k VALUES(3175546974276630385)`,
		`CREATE TABLE kr(kk REAL)`,
		`INSERT INTO kr VALUES(3175546974276630385)`,
		`CREATE TABLE kt(kk TEXT)`,
		`INSERT INTO kt VALUES('9999999999999999999')`,
		`CREATE TABLE sx(x TEXT)`,
		`CREATE UNIQUE INDEX sx_i ON sx(x)`,
		`INSERT INTO sx VALUES('2'),('abc'),('10')`,
		`CREATE TABLE rr(rowid INTEGER, y)`,
		`CREATE UNIQUE INDEX rr_i ON rr(rowid)`,
		`INSERT INTO rr VALUES(2,'a'),(3175546974276630385,'b')`,
	}
	for _, sql := range setup {
		if r := db.Exec(sql); r.Error != nil {
			t.Fatalf("%s: %v", sql, r.Error)
		}
	}

	count := func(sql string) int64 {
		t.Helper()
		r := db.Query(sql)
		if r.Error != nil {
			t.Fatalf("%s: %v", sql, r.Error)
		}
		if len(r.Rows) != 1 || len(r.Rows[0]) != 1 {
			t.Fatalf("%s: want one scalar row, got %v", sql, r.Rows)
		}
		n, ok := r.Rows[0][0].(int64)
		if !ok {
			t.Fatalf("%s: want integer count, got %v (%T)", sql, r.Rows[0][0], r.Rows[0][0])
		}
		return n
	}

	// The residue slice itself: the INTEGER probe keeps its storage class
	// under the REAL index key, so the seek compares exactly and the row
	// (stored a few ULPs above the integer) satisfies "<c0".
	cases := []struct {
		sql  string
		want int64
	}{
		{`SELECT count(*) FROM t0 WHERE 3175546974276630385 < c0`, 1},
		{`SELECT count(*) FROM t0 WHERE 3175546974276630385 <= c0`, 1},
		{`SELECT count(*) FROM t0 WHERE c0 > 3175546974276630385`, 1},
		{`SELECT count(*) FROM t0 WHERE c0 >= 3175546974276630385`, 1},
		{`SELECT count(*) FROM t0 WHERE 3175546974276630385 > c0`, 2},
		{`SELECT count(*) FROM t0 WHERE c0 < 3175546974276630385`, 2},
		{`SELECT count(*) FROM t0 WHERE 3175546974276630385 = c0`, 0},
		// BETWEEN: the integer endpoints bound both halves.
		{`SELECT count(*) FROM t0 WHERE c0 BETWEEN 1 AND 3175546974276630385`, 1},
		{`SELECT count(*) FROM t0 WHERE c0 BETWEEN 3175546974276630385 AND 1e19`, 1},
		// A TEXT-affinity key still converts a numeric probe to text:
		// 'abc' > '2', '10' < '2'.
		{`SELECT count(*) FROM sx WHERE x > 2`, 1},
		{`SELECT count(*) FROM sx WHERE x < 2`, 1},
		{`SELECT count(*) FROM sx WHERE x > '2'`, 1},
		// A declared column named "rowid" keeps its own affinity (it is not
		// the rowid), so the INTEGER-affinity key compares numerically.
		{`SELECT count(*) FROM rr WHERE rowid > 2`, 1},
		{`SELECT count(*) FROM rr WHERE rowid > 2.0`, 1},
		// The probe's operand affinity rules the seek: an untyped bound column
		// makes the comparison BLOB-affine (no conversion, 1 row); a REAL one
		// converts and misses (0 rows).
		{`SELECT count(*) FROM t0, k WHERE t0.c0 > k.kk`, 1},
		{`SELECT count(*) FROM t0, k WHERE k.kk < t0.c0`, 1},
		{`SELECT count(*) FROM t0, kr WHERE t0.c0 > kr.kk`, 0},
		{`SELECT count(*) FROM t0, kr WHERE kr.kk < t0.c0`, 0},
	}
	for _, c := range cases {
		if got := count(c.sql); got != c.want {
			t.Errorf("%s: got %d, want %d", c.sql, got, c.want)
		}
	}
}
