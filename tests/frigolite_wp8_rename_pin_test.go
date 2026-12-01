package tests

import . "github.com/pijalu/frigolite"

import (
	"strings"
	"testing"
)

// TestNativeAlterRenameEmptyIn pins altertab3's two empty-IN rename rules:
// a bare column operand of an empty IN list is left alone, but a column
// nested in a function operand of the same empty IN list is renamed.
func TestNativeAlterRenameEmptyIn(t *testing.T) {
	t.Run("bare-column-in-view", func(t *testing.T) {
		db, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for _, sql := range []string{
			"CREATE TABLE t1(a, b, c, d)",
			"CREATE VIEW v1 AS SELECT * FROM t1 WHERE a=1 OR (b IN ())",
			"ALTER TABLE t1 RENAME b TO bbb",
		} {
			if r := db.Exec(sql); r.Error != nil {
				t.Fatalf("%s: %v", sql, r.Error)
			}
		}
		r := db.Query("SELECT sql FROM sqlite_master WHERE name='v1'")
		if r.Error != nil {
			t.Fatal(r.Error)
		}
		got := flattenResult("", r)
		want := "CREATE VIEW v1 AS SELECT * FROM t1 WHERE a=1 OR (b IN ())"
		if got != want {
			t.Fatalf("view SQL:\n got: %s\nwant: %s", got, want)
		}
	})

	t.Run("function-in-index", func(t *testing.T) {
		db, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for _, sql := range []string{
			"CREATE TABLE t2(c0)",
			"CREATE INDEX i2 ON t2((LIKELIHOOD(c0, 1.0) IN ()))",
			"ALTER TABLE t2 RENAME COLUMN c0 TO c1",
		} {
			if r := db.Exec(sql); r.Error != nil {
				t.Fatalf("%s: %v", sql, r.Error)
			}
		}
		r := db.Query("SELECT sql FROM sqlite_master WHERE name='i2'")
		if r.Error != nil {
			t.Fatal(r.Error)
		}
		got := strings.TrimSpace(flattenResult("", r))
		if !strings.Contains(got, "LIKELIHOOD(c1, 1.0)") {
			t.Fatalf("index SQL did not rename nested column: %s", got)
		}
	})
	t.Run("failed-rename-is-atomic", func(t *testing.T) {
		db, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for _, sql := range []string{
			"CREATE TABLE t1(a INT, b REAL, c TEXT, d BLOB, e ANY)",
			"CREATE INDEX t1abx ON t1(a, b, a+b) WHERE c IS NOT NULL",
			"CREATE VIEW t2 AS SELECT a+10, b*5.0, xyz FROM t1",
			"CREATE TABLE schema_copy(name TEXT, sql TEXT)",
			"INSERT INTO schema_copy(name,sql) SELECT name, sql FROM sqlite_schema WHERE sql IS NOT NULL",
		} {
			if r := db.Exec(sql); r.Error != nil {
				t.Fatalf("%s: %v", sql, r.Error)
			}
		}
		// 23.1 fails on the broken view; 23.3 renames with writable_schema
		// inside a transaction that is rolled back.
		if r := db.Exec("ALTER TABLE t1 RENAME COLUMN e TO eeee"); r.Error == nil {
			t.Fatal("expected view-based ALTER to fail")
		}
		if r := db.Exec("\n BEGIN;\n PRAGMA writable_schema=ON;\n ALTER TABLE t1 RENAME COLUMN e TO eeee;\n PRAGMA writable_schema=OFF;\n ROLLBACK;\n"); r.Error != nil {
			t.Fatal(r.Error)
		}
		if r := db.Exec("DROP VIEW t2"); r.Error != nil {
			t.Fatal(r.Error)
		}
		if r := db.Exec("CREATE TRIGGER r3 AFTER INSERT ON t1 BEGIN INSERT INTO t3(x,y) VALUES(new.a, new.b); INSERT INTO t4(p) VALUES(new.c); END"); r.Error != nil {
			t.Fatal(r.Error)
		}
		if r := db.Exec("DELETE FROM schema_copy"); r.Error != nil {
			t.Fatal(r.Error)
		}
		if r := db.Exec("INSERT INTO schema_copy(name,sql) SELECT name, sql FROM sqlite_schema WHERE sql IS NOT NULL"); r.Error != nil {
			t.Fatal(r.Error)
		}
		r := db.Query("\n BEGIN;\n PRAGMA writable_schema=ON;\n ALTER TABLE t1 RENAME COLUMN e TO eeee;\n PRAGMA writable_schema=OFF;\n SELECT name FROM sqlite_master\n     WHERE (name, sql) NOT IN (SELECT name, sql FROM schema_copy);\n ROLLBACK;\n")
		if r.Error != nil {
			t.Fatal(r.Error)
		}
		got := strings.TrimSpace(flattenResult("", r))
		if got != "t1" {
			t.Fatalf("changed schema names:\n got: %s\nwant: t1", got)
		}
	})
}
