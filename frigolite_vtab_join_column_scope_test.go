package frigolite_test

import (
	"testing"

	"github.com/pijalu/frigolite"
)

// Pins the join-operand column-use scope for virtual tables (rtree1-9.2/9.3):
// the materialized instance must keep every column the JOIN operand itself
// references, not the columns the statement's FIRST FROM term references.
// Collecting the wrong side's names reduced the inner rtree instance to the
// outer term's columns, so `b2.maxX` read NULL and
// `SELECT count(*) FROM bar b1, bar b2 WHERE b1.minX <= b2.maxX` returned 0
// instead of 3.
//
// Oracle (sqlite3 3.54.0) for the schema below:
//
//	SELECT count(*) FROM p b1, bar b2 WHERE b1.minX <= b2.maxX;   -> 3
//	SELECT count(*) FROM bar b1, bar b2 WHERE b1.minX <= b2.maxX; -> 3
//	SELECT count(*) FROM bar b1, bar b2 WHERE b1.maxY <= b2.minY; -> 2
//	SELECT count(*) FROM p b1, bar b2 WHERE b2.maxX >= b1.id;     -> 2
//	SELECT b1.id, b2.maxX, b2.maxY FROM p b1, bar b2
//	  ORDER BY b1.id, b2.maxX;                                    -> 1|0.0|0.0 1|2.0|4.0 2|0.0|0.0 2|2.0|4.0
func TestVtabJoinOperandColumnScope(t *testing.T) {
	db, err := frigolite.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	for _, sql := range []string{
		`CREATE VIRTUAL TABLE bar USING rtree (id, minX, maxX, minY, maxY)`,
		`INSERT INTO bar VALUES(NULL,0,0,0,0),(NULL,1,2,3,4)`,
		`CREATE TABLE p(id, minX, maxX, minY, maxY)`,
		`INSERT INTO p VALUES(1,0,0,0,0),(2,1,2,3,4)`,
	} {
		if r := db.Exec(sql); r.Error != nil {
			t.Fatalf("%s: %v", sql, r.Error)
		}
	}

	counts := []struct {
		sql  string
		want int64
	}{
		{`SELECT count(*) FROM p b1, bar b2 WHERE b1.minX <= b2.maxX`, 3},
		{`SELECT count(*) FROM bar b1, bar b2 WHERE b1.minX <= b2.maxX`, 3},
		{`SELECT count(*) FROM bar b1, bar b2 WHERE b1.maxY <= b2.minY`, 2},
		{`SELECT count(*) FROM p b1, bar b2 WHERE b2.maxX >= b1.id`, 2},
	}
	for _, c := range counts {
		r := db.Query(c.sql)
		if r.Error != nil {
			t.Fatalf("%s: %v", c.sql, r.Error)
		}
		if len(r.Rows) != 1 || len(r.Rows[0]) != 1 {
			t.Fatalf("%s: want one scalar row, got %v", c.sql, r.Rows)
		}
		got, _ := r.Rows[0][0].(int64)
		if got != c.want {
			t.Errorf("%s: got %d, want %d", c.sql, got, c.want)
		}
	}

	// The projected inner-alias coordinate columns must carry the instance's
	// own values, not NULL (the null-instead-of-value symptom).
	r := db.Query(`SELECT b1.id, b2.maxX, b2.maxY FROM p b1, bar b2 ORDER BY b1.id, b2.maxX`)
	if r.Error != nil {
		t.Fatalf("projection query: %v", r.Error)
	}
	type triple struct {
		id   int64
		maxX float64
		maxY float64
	}
	want := []triple{{1, 0, 0}, {1, 2, 4}, {2, 0, 0}, {2, 2, 4}}
	if len(r.Rows) != len(want) {
		t.Fatalf("projection rows: got %v, want %d rows", r.Rows, len(want))
	}
	for i, w := range want {
		row := r.Rows[i]
		if len(row) != 3 {
			t.Fatalf("projection row %d: got %v, want 3 cells", i, row)
		}
		id, _ := row[0].(int64)
		maxX, _ := row[1].(float64)
		maxY, _ := row[2].(float64)
		if id != w.id || maxX != w.maxX || maxY != w.maxY {
			t.Errorf("projection row %d: got %v %v %v, want %v %v %v", i, id, maxX, maxY, w.id, w.maxX, w.maxY)
		}
	}
}
