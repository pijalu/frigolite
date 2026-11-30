package frigolite_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/pijalu/frigolite"
)

func flattenUpsertIdentityRows(rows [][]interface{}) string {
	parts := make([]string, len(rows))
	for i, row := range rows {
		cells := make([]string, len(row))
		for j, cell := range row {
			cells[j] = fmt.Sprint(cell)
		}
		parts[i] = strings.Join(cells, " ")
	}
	return strings.Join(parts, " | ")
}

// TestNativeUpsertRowIdentityAndIndexMaintenance pins the SQLite DO UPDATE
// contract that the conflict row is updated as a real row: changing an
// INTEGER PRIMARY KEY moves the rowid, and changing indexed columns rewrites
// the matching index entries. Oracle: sqlite3 3.54.0.
func TestNativeUpsertRowIdentityAndIndexMaintenance(t *testing.T) {
	t.Run("ipk move", func(t *testing.T) {
		db, err := frigolite.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		for _, sql := range []string{
			"CREATE TABLE t1(a INTEGER PRIMARY KEY, b, c UNIQUE)",
			"INSERT INTO t1 VALUES(1, NULL, 'one'), (2, NULL, 'two'), (3, NULL, 'three')",
			"INSERT INTO t1 VALUES(2, NULL, 'zero') ON CONFLICT (a) DO UPDATE SET (b, c) = ('x', 'y')",
			"INSERT INTO t1 VALUES(1, NULL, NULL) ON CONFLICT (a) DO UPDATE SET (c, a) = ('four', 4)",
		} {
			if res := db.Exec(sql); res.Error != nil {
				t.Fatalf("%s: %v", sql, res.Error)
			}
		}
		res := db.Query("SELECT rowid, * FROM t1 ORDER BY 1")
		if res.Error != nil {
			t.Fatal(res.Error)
		}
		want := "2 2 x y | 3 3 <nil> three | 4 4 <nil> four"
		if got := flattenUpsertIdentityRows(res.Rows); got != want {
			t.Fatalf("got [%s], want [%s]", got, want)
		}
	})

	t.Run("expression index", func(t *testing.T) {
		db, err := frigolite.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		for _, sql := range []string{
			"CREATE TABLE t0(c0 REAL UNIQUE, c1)",
			"CREATE UNIQUE INDEX test800i0 ON t0(0 || c1)",
			"INSERT INTO t0(c0, c1) VALUES(1, 2), (2, 1)",
			"INSERT INTO t0(c0) VALUES(1) ON CONFLICT(c0) DO UPDATE SET c1 = excluded.c0",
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
	})
}
