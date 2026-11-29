// Expression-key GROUP BY streaming: the grouped feed's expression key
// terms (PLAN_2026-11-30_STREAM_GROUPBY.md slice 1) must produce rows
// byte-identical to the sqlite3 3.54 oracle — these expectations are the
// oracle's exact outputs for the 40-row fixture (b = i%9, c = 'g'+(i%5)).

package frigolite_test

import (
	"strconv"
	"testing"

	"github.com/pijalu/frigolite"
)

func TestNativeGroupByExpressionKeyStream(t *testing.T) {
	db, err := frigolite.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	must := func(sql string) {
		if r := db.Exec(sql); r.Error != nil {
			t.Fatalf("%s: %v", sql, r.Error)
		}
	}
	must("CREATE TABLE t(a INTEGER PRIMARY KEY, b INTEGER, c TEXT)")
	for i := 1; i <= 40; i++ {
		must("INSERT INTO t VALUES(" + strconv.Itoa(i) + "," + strconv.Itoa(i%9) + ",'g" + strconv.Itoa(i%5) + "')")
	}
	cases := []struct {
		name  string
		query string
		rows  [][]interface{}
	}{
		{"ArithmeticModuloOrdinal", `SELECT b%3, count(*) FROM t GROUP BY 1`, [][]interface{}{
			{int64(0), int64(13)},
			{int64(1), int64(14)},
			{int64(2), int64(13)},
		}},
		{"TwoTermOrdinalMixed", `SELECT b%3, c, count(*), sum(b) FROM t GROUP BY 1, 2`, [][]interface{}{
			{int64(0), "g0", int64(2), int64(9)},
			{int64(0), "g1", int64(3), int64(9)},
			{int64(0), "g2", int64(2), int64(3)},
			{int64(0), "g3", int64(3), int64(9)},
			{int64(0), "g4", int64(3), int64(9)},
			{int64(1), "g0", int64(3), int64(12)},
			{int64(1), "g1", int64(3), int64(12)},
			{int64(1), "g2", int64(3), int64(12)},
			{int64(1), "g3", int64(2), int64(5)},
			{int64(1), "g4", int64(3), int64(12)},
			{int64(2), "g0", int64(3), int64(15)},
			{int64(2), "g1", int64(2), int64(10)},
			{int64(2), "g2", int64(3), int64(15)},
			{int64(2), "g3", int64(3), int64(15)},
			{int64(2), "g4", int64(2), int64(7)},
		}},
		{"NullIfKeyTerm", `SELECT NULLIF(b, 3), count(*) FROM t GROUP BY 1`, [][]interface{}{
			{nil, int64(5)},
			{int64(0), int64(4)},
			{int64(1), int64(5)},
			{int64(2), int64(5)},
			{int64(4), int64(5)},
			{int64(5), int64(4)},
			{int64(6), int64(4)},
			{int64(7), int64(4)},
			{int64(8), int64(4)},
		}},
		{"ConcatKeyTerm", `SELECT b || 'x', count(*) FROM t GROUP BY 1`, [][]interface{}{
			{"0x", int64(4)},
			{"1x", int64(5)},
			{"2x", int64(5)},
			{"3x", int64(5)},
			{"4x", int64(5)},
			{"5x", int64(4)},
			{"6x", int64(4)},
			{"7x", int64(4)},
			{"8x", int64(4)},
		}},
		{"MinMaxAggregates", `SELECT b%3, min(c), max(a) FROM t GROUP BY 1`, [][]interface{}{
			{int64(0), "g0", int64(39)},
			{int64(1), "g0", int64(40)},
			{int64(2), "g0", int64(38)},
		}},
		{"WhereFiltered", `SELECT b%3, count(*) FROM t WHERE a > 10 GROUP BY 1`, [][]interface{}{
			{int64(0), int64(10)},
			{int64(1), int64(10)},
			{int64(2), int64(10)},
		}},
		{"ExprInGroupByClause", `SELECT b/2, count(*) FROM t GROUP BY b/2`, [][]interface{}{
			{int64(0), int64(9)},
			{int64(1), int64(10)},
			{int64(2), int64(9)},
			{int64(3), int64(8)},
			{int64(4), int64(4)},
		}},
		{"NegatedKeyTerm", `SELECT -b, count(*) FROM t GROUP BY -b`, [][]interface{}{
			{int64(-8), int64(4)},
			{int64(-7), int64(4)},
			{int64(-6), int64(4)},
			{int64(-5), int64(4)},
			{int64(-4), int64(5)},
			{int64(-3), int64(5)},
			{int64(-2), int64(5)},
			{int64(-1), int64(5)},
			{int64(0), int64(4)},
		}},
		{"CompoundArithmeticKey", `SELECT b%3*10+b, count(*) FROM t GROUP BY 1`, [][]interface{}{
			{int64(0), int64(4)},
			{int64(3), int64(5)},
			{int64(6), int64(4)},
			{int64(11), int64(5)},
			{int64(14), int64(5)},
			{int64(17), int64(4)},
			{int64(22), int64(5)},
			{int64(25), int64(4)},
			{int64(28), int64(4)},
		}},
		{"AbsDifferenceKey", `SELECT abs(b-4), count(*) FROM t GROUP BY 1`, [][]interface{}{
			{int64(0), int64(5)},
			{int64(1), int64(9)},
			{int64(2), int64(9)},
			{int64(3), int64(9)},
			{int64(4), int64(8)},
		}},
		{"AggFamilyBreadth", `SELECT b%3, total(b), avg(b), count(c) FROM t GROUP BY 1`, [][]interface{}{
			{int64(0), int64(39), int64(3), int64(13)},
			{int64(1), int64(53), 3.7857142857142856, int64(14)},
			{int64(2), int64(62), 4.769230769230769, int64(13)},
		}},
		{"TextColumnKey", `SELECT c, count(*) FROM t GROUP BY c`, [][]interface{}{
			{"g0", int64(8)},
			{"g1", int64(8)},
			{"g2", int64(8)},
			{"g3", int64(8)},
			{"g4", int64(8)},
		}},
		{"TwoArithmeticTerms", `SELECT b%2, b%5, count(*) FROM t GROUP BY 1, 2`, [][]interface{}{
			{int64(0), int64(0), int64(4)},
			{int64(0), int64(1), int64(4)},
			{int64(0), int64(2), int64(5)},
			{int64(0), int64(3), int64(4)},
			{int64(0), int64(4), int64(5)},
			{int64(1), int64(0), int64(4)},
			{int64(1), int64(1), int64(5)},
			{int64(1), int64(2), int64(4)},
			{int64(1), int64(3), int64(5)},
		}},
		{"ShiftedArithmeticKey", `SELECT b*2-1, count(*) FROM t GROUP BY 1`, [][]interface{}{
			{int64(-1), int64(4)},
			{int64(1), int64(5)},
			{int64(3), int64(5)},
			{int64(5), int64(5)},
			{int64(7), int64(5)},
			{int64(9), int64(4)},
			{int64(11), int64(4)},
			{int64(13), int64(4)},
			{int64(15), int64(4)},
		}},
		{"WhereNonTermRef", `SELECT b%3, sum(b), count(*) FROM t WHERE c <> 'g3' GROUP BY 1`, [][]interface{}{
			{int64(0), int64(30), int64(10)},
			{int64(1), int64(48), int64(12)},
			{int64(2), int64(47), int64(10)},
		}},
	}
	for _, tc := range cases {
		r := db.Query(tc.query)
		if r.Error != nil {
			t.Errorf("%s: %v", tc.name, r.Error)
			continue
		}
		if len(r.Rows) != len(tc.rows) {
			t.Errorf("%s: %d rows, want %d", tc.name, len(r.Rows), len(tc.rows))
			continue
		}
		for i, want := range tc.rows {
			got := r.Rows[i]
			if len(got) != len(want) {
				t.Errorf("%s row %d: %d cols, want %d", tc.name, i, len(got), len(want))
				continue
			}
			for j := range want {
				wv := want[j]
				gv := got[j]
				if gv == nil || wv == nil {
					if gv != wv {
						t.Errorf("%s row %d col %d: got %v, want %v", tc.name, i, j, gv, wv)
					}
					continue
				}
				gf, gok := gv.(float64)
				wf, wok := wv.(float64)
				gi, giok := gv.(int64)
				wi, wiok := wv.(int64)
				if gok && wiok {
					// A numeric expectation typed int64 may arrive as the
					// aggregate's REAL result (TOTAL/AVG): compare exactly.
					if gf != float64(wi) {
						t.Errorf("%s row %d col %d: got %v, want %v", tc.name, i, j, gf, wv)
					}
					continue
				}
				if giok && wok {
					if float64(gi) != wf {
						t.Errorf("%s row %d col %d: got %v, want %v", tc.name, i, j, gv, wf)
					}
					continue
				}
				if gok && wok {
					if gf != wf {
						t.Errorf("%s row %d col %d: got %v, want %v", tc.name, i, j, gf, wf)
					}
					continue
				}
				if gv != wv {
					t.Errorf("%s row %d col %d: got %v (%T), want %v (%T)", tc.name, i, j, gv, gv, wv, wv)
				}
			}
		}
	}
	// Edge shapes: an empty table emits zero groups; a single row forms one
	// group counting 1.
	must("CREATE TABLE empty(a INTEGER PRIMARY KEY, b INTEGER)")
	r := db.Query("SELECT b%3, count(*) FROM empty GROUP BY 1")
	if r.Error != nil {
		t.Errorf("empty table: %v", r.Error)
	} else if len(r.Rows) != 0 {
		t.Errorf("empty table: %d rows, want 0", len(r.Rows))
	}
	r = db.Query("SELECT b, count(*) FROM t WHERE a = 7 GROUP BY b")
	if r.Error != nil {
		t.Errorf("single group: %v", r.Error)
	} else if len(r.Rows) != 1 || r.Rows[0][1] != int64(1) {
		t.Errorf("single group: got %v, want one row counting 1", r.Rows)
	}
}
